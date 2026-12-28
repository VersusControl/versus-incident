import { expect, test, type Page, type Route } from "@playwright/test";
import * as path from "node:path";
import { captureDir, capturePath } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings } from "./support/axe";

const screenshotDir = captureDir();
const fixedTime = "2026-09-10T12:00:00Z";

type Snapshot = Record<string, unknown>;

// A heatmap tile is named by what it shows: the impact, then the service.
const impacts = "(Degraded|Critical|Warning|Worsening|Unknown|Normal)";
const anyTile = new RegExp(`^${impacts} \\S`);
const tileName = (service: string) => new RegExp(`^${impacts} ${service.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}( |$)`);

function emptySnapshot(): Snapshot {
  return {
    snapshot_id: "",
    generated_at: fixedTime,
    latest_attempt: "0001-01-01T00:00:00Z",
    next_collection_at: "0001-01-01T00:00:00Z",
    settings_revision: 0,
    window_seconds: 300,
    services: [],
    domains: [],
    facets: {},
    coverage: { total_services: 0, observed_services: 0, partial: false },
    capabilities: [
      { family: "logs", measures: { activity: { state: "not_configured", reason_code: "source_not_configured", action_id: "connect_log_source" } } },
      { family: "internal", measures: { incidents: { state: "ready" }, patterns: { state: "ready" } } },
      { family: "metrics", measures: { latency: { state: "restricted", reason_code: "enterprise_required" } } },
      { family: "traces", measures: { request_context: { state: "restricted", reason_code: "enterprise_required" } } },
    ],
  };
}

function liveSnapshot(): Snapshot {
  return {
    ...emptySnapshot(),
    snapshot_id: "snap-live",
    latest_attempt: fixedTime,
    latest_success: fixedTime,
    next_collection_at: "2026-09-10T12:01:00Z",
    services: [
      {
        org_id: "default",
        service: "checkout-service-with-a-long-production-name",
        domain: "Customer checkout and payment processing",
        kind: "unknown",
        severity: "pressure",
        assessment_basis: "Logs + patterns + incidents",
        logs: { service: "checkout-service-with-a-long-production-name", source_id: "", matched_logs: 1284, unique_patterns: 12, new_patterns: 2, unknown_patterns: 1, spiking_patterns: 2, severity_counts: { warning: 4 }, latest_observation: fixedTime, estimated: true },
        availability: { logs: { state: "ready" }, internal: { state: "ready" } },
        active_incidents: 1,
      },
      {
        org_id: "default",
        service: "catalog",
        domain: "Ungrouped",
        kind: "unknown",
        severity: "nominal",
        assessment_basis: "Patterns + incidents",
        logs: { service: "catalog", source_id: "", matched_logs: 0, unique_patterns: 0, new_patterns: 0, unknown_patterns: 0, spiking_patterns: 0, severity_counts: {}, estimated: false },
        availability: { logs: { state: "no_data" }, internal: { state: "ready" } },
        active_incidents: 0,
      },
    ],
    domains: [
      { name: "Customer checkout and payment processing", severity: "pressure", service_count: 1, observed_count: 1, affected_count: 1 },
      { name: "Ungrouped", severity: "nominal", service_count: 1, observed_count: 1, affected_count: 0 },
    ],
    facets: { pressure: 1, nominal: 1 },
    coverage: { total_services: 2, observed_services: 2, partial: false },
    capabilities: [
      { family: "logs", measures: { activity: { state: "ready" }, patterns: { state: "ready" }, anomalies: { state: "ready" } } },
      { family: "internal", measures: { incidents: { state: "ready" }, patterns: { state: "ready" } } },
      { family: "metrics", measures: { latency: { state: "restricted", reason_code: "enterprise_required" } } },
      { family: "traces", measures: { request_context: { state: "restricted", reason_code: "enterprise_required" } } },
    ],
  };
}

function enterpriseSnapshot(): Snapshot {
  const snapshot = liveSnapshot();
  const services = snapshot.services as Array<Record<string, unknown>>;
  services[0] = {
    ...services[0],
    active_incidents: 0,
    severity: "critical",
    base_severity: "pressure",
    assessment_basis: "Logs + patterns + incidents + Metrics + Traces",
    evidence: [
      { org_id: "acme", service: "checkout-service-with-a-long-production-name", family: "metrics", measure: "latency", value: 284.5, unit: "ms", availability: { state: "ready" }, source_ref: "prometheus", signal_ref: "latency_p99", observed_at: fixedTime, window_start: "2026-09-10T11:55:00Z", window_end: fixedTime, fresh_until: "2026-09-10T12:05:00Z", provenance: "learned_latest" },
      { org_id: "acme", service: "checkout-service-with-a-long-production-name", family: "metrics", measure: "request_error_ratio", value: 0.0375, unit: "ratio", availability: { state: "ready" }, source_ref: "prometheus", signal_ref: "error_rate", observed_at: fixedTime, window_start: "2026-09-10T11:55:00Z", window_end: fixedTime, fresh_until: "2026-09-10T12:05:00Z", provenance: "learned_latest" },
      { org_id: "acme", service: "checkout-service-with-a-long-production-name", family: "metrics", measure: "throughput", value: 42, unit: "req/s", availability: { state: "ready" }, source_ref: "prometheus", signal_ref: "request_rate", observed_at: fixedTime, window_start: "2026-09-10T11:55:00Z", window_end: fixedTime, fresh_until: "2026-09-10T12:05:00Z", provenance: "learned_latest" },
    ],
    assessment: { org_id: "acme", service: "checkout-service-with-a-long-production-name", regression_score: 82, regressing: true, silent: true, confidence: 0.91, reason_code: "baseline_regression", drivers: [{ family: "traces", measure: "latency", operation: "POST /checkout" }], included_families: ["metrics", "traces"], algorithm_version: "learned-adverse-z-v2", baseline_reference: "learned:traces:latency_p99", assessed_at: fixedTime, fresh_until: "2026-09-10T12:05:00Z", severity: "critical", raise_severity: true, alert_state_known: true },
  };
  return {
    ...snapshot,
    services,
    facets: { critical: 1, nominal: 1, regressing: 1, silent_regressions: 1 },
    capabilities: [
      { family: "logs", measures: { activity: { state: "ready" }, patterns: { state: "ready" }, anomalies: { state: "ready" } } },
      { family: "internal", measures: { incidents: { state: "ready" }, patterns: { state: "ready" } } },
      { family: "metrics", measures: { latency: { state: "ready" }, request_error_ratio: { state: "ready" }, throughput: { state: "ready" } } },
      { family: "assessment", measures: { regression_score: { state: "ready" }, silent: { state: "ready" } } },
    ],
  };
}

function staleSnapshot(): Snapshot {
  const snapshot = enterpriseSnapshot();
  const services = snapshot.services as Array<Record<string, unknown>>;
  const checkout = services[0];
  const logs = checkout.logs as Record<string, unknown>;
  const assessment = checkout.assessment as Record<string, unknown>;
  services[0] = {
    ...checkout,
    logs: { ...logs, latest_observation: "2026-09-10T11:50:00Z" },
    availability: {
      logs: { state: "stale", reason_code: "stale_baseline" },
      internal: { state: "ready" },
      "assessment.regression_score": { state: "stale", reason_code: "stale_baseline" },
    },
    evidence: [
      { org_id: "acme", service: checkout.service, family: "metrics", measure: "latency", value: null, unit: "ms", availability: { state: "no_data", reason_code: "no_observations_in_window" }, source_ref: "prometheus", signal_ref: "latency_p99", observed_at: "0001-01-01T00:00:00Z", window_start: "2026-09-10T11:55:00Z", window_end: fixedTime },
    ],
    assessment: { ...assessment, silent: true },
  };
  return { ...snapshot, services };
}

function topologyFor(health: Snapshot): Snapshot {
  if (!health.snapshot_id) {
    return {
      availability: "ready",
      provenance: ["static_config"],
      nodes: [{ service: "checkout" }, { service: "database" }],
      edges: [{ service: "checkout", depends_on: "database", source: "static_config" }],
    };
  }
  return {
    availability: "ready",
    provenance: ["operator_config"],
    nodes: [
      { service: "catalog" },
      { service: "checkout-service-with-a-long-production-name" },
      { service: "payments-database-with-a-long-production-name" },
    ],
    edges: [
      { service: "checkout-service-with-a-long-production-name", depends_on: "catalog", source: "operator_config" },
      { service: "checkout-service-with-a-long-production-name", depends_on: "payments-database-with-a-long-production-name", source: "operator_config" },
    ],
  };
}

async function json(route: Route, body: unknown, status = 200) {
  await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
}

async function installApi(page: Page, health: Snapshot) {
  const state = {
    health,
    agentConfig: { enable: true, mode: "detect", ai: { enable: false, provider: "", model: "" }, sources: [] },
    status: { patterns: 124, dirty: false, shadow_events: 28, detect_events: 42 },
    baselines: [] as Array<{ type: string; confident: boolean }>,
    baselinesStatus: 403,
    topology: topologyFor(health),
    topologyStatus: 200,
    topologyRequests: 0,
    settings: { interval_seconds: 60, window_seconds: 300, revision: 0 },
    patchBodies: [] as unknown[],
  };
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const requestPath = url.pathname;

    if (requestPath === "/api/auth/gateway-session" && request.method() === "POST") {
      return route.fulfill({ status: 204, headers: { "Set-Cookie": "versus_gateway_session=service-health-test; Path=/; HttpOnly; SameSite=Strict" }, body: "" });
    }
    // A licensed deployment reaches the baselines route even when it fails; only
    // a community answer (403/404) makes the app skip it and show the upsell.
    if (requestPath === "/enterprise/api/sso/deployment" && state.baselinesStatus !== 403 && state.baselinesStatus !== 404) return json(route, { org: "default" });
    if (requestPath.endsWith("/deployment") || requestPath.includes("/sso/")) return json(route, { error: "community" }, 403);
    if (requestPath === "/api/admin/config/agent") return json(route, state.agentConfig);
    if (requestPath === "/api/incidents") return json(route, []);
    if (requestPath === "/api/incidents/counts") return json(route, { ai_detect: 0, webhook: 0, total: 0 });
    if (requestPath === "/api/agent/status") return json(route, state.status);
    if (requestPath === "/api/agent/shadow/stats") return json(route, { events: 28, total_signals: 540, total_occurrences: 28, verdict_spike: 8, verdict_unknown: 0 });
    if (requestPath === "/api/agent/detect/stats") return json(route, { outcome_emitted: 12, outcome_cached: 29, outcome_ai_error: 1, verdict_spike: 18, verdict_unknown: 7, verdict_normal: 17, severity_high: 9, severity_medium: 14, severity_low: 19 });
    if (requestPath === "/api/agent/patterns") return json(route, { patterns: [
      { id: "checkout-timeout", template: "checkout request timed out after <*> ms", count: 1240, baseline_frequency: 2.4, verdict: "known" },
      { id: "payment-retry", template: "payment provider retry attempt <*>", count: 386, baseline_frequency: 0.8, verdict: "" },
      { id: "catalog-response", template: "catalog request completed status <*>", count: 2432, baseline_frequency: 8.2, verdict: "known" },
    ] });
    if (requestPath === "/api/agent/shadow") return json(route, { events: [
      { pattern_id: "checkout-timeout", first_seen: fixedTime, last_seen: fixedTime, verdict: "spike", sample_message: "Checkout requests are timing out" },
      { pattern_id: "payment-retry", first_seen: fixedTime, last_seen: fixedTime, verdict: "unknown", sample_message: "Payment provider retry detected" },
    ] });
    if (requestPath === "/api/agent/baselines") return json(route, state.baselinesStatus === 200 ? { org: "default", count: state.baselines.length, baselines: state.baselines } : { error: "community" }, state.baselinesStatus);
    if (requestPath === "/api/agent/services" && request.method() === "GET") {
      return json(route, { services: { checkout: { first_seen: fixedTime, manual: false, in_grace: false, grace_seconds_remaining: 0 } }, total: 1, next_offset: null });
    }
    if (requestPath === "/api/agent/service-health") return json(route, state.health);
    if (requestPath === "/api/agent/service-topology") {
      state.topologyRequests += 1;
      if (state.topologyStatus !== 200) return json(route, { error: "private topology policy" }, state.topologyStatus);
      return json(route, state.topology);
    }
    if (requestPath === "/api/agent/service-health/settings" && request.method() === "GET") return json(route, state.settings);
    if (requestPath === "/api/agent/service-health/settings" && request.method() === "PATCH") {
      const body = request.postDataJSON();
      state.patchBodies.push(body);
      state.settings = { interval_seconds: body.interval_seconds, window_seconds: body.window_seconds, revision: state.settings.revision + 1 };
      return json(route, state.settings);
    }
    return json(route, {});
  });
  return state;
}

async function openAuthenticated(page: Page, route: string) {
  await page.goto(route);
  const secret = page.getByLabel("Gateway secret");
  if (await secret.isVisible().catch(() => false)) {
    await secret.fill("service-health-test");
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
  }
  await expect(page.getByTestId("app-authenticated")).toBeVisible();
}

async function expectNoHorizontalOverflow(page: Page) {
  await expect.poll(async () => page.evaluate(() => ({
    body: document.body.scrollWidth <= window.innerWidth,
    root: document.documentElement.scrollWidth <= window.innerWidth,
  }))).toEqual({ body: true, root: true });
}

async function expectPanelWithinViewport(page: Page) {
  const panel = page.getByRole("dialog").locator("aside");
  await expect.poll(async () => {
    const box = await panel.boundingBox();
    return box?.x ?? -Infinity;
  }).toBeGreaterThanOrEqual(-1);
  await expect.poll(async () => {
    const box = await panel.boundingBox();
    return box ? box.x + box.width : Infinity;
  }).toBeLessThanOrEqual(page.viewportSize()?.width ?? 0);
}

async function expectPanelLayout(page: Page) {
  const panel = page.getByRole("dialog").locator("aside");
  const header = panel.locator(":scope > div").first();
  const body = panel.locator(":scope > .overlay-body");
  const footer = panel.locator(":scope > div").last();
  const [panelBox, headerBox, bodyBox, footerBox] = await Promise.all([
    panel.boundingBox(), header.boundingBox(), body.boundingBox(), footer.boundingBox(),
  ]);
  expect(panelBox).not.toBeNull();
  expect(headerBox).not.toBeNull();
  expect(bodyBox).not.toBeNull();
  expect(footerBox).not.toBeNull();
  expect(bodyBox!.y).toBeGreaterThanOrEqual(headerBox!.y + headerBox!.height - 1);
  expect(bodyBox!.y + bodyBox!.height).toBeLessThanOrEqual(footerBox!.y + 1);
  expect(await body.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true);
  await expect(panel.getByRole("heading", { level: 2 })).not.toBeEmpty();
}

test("Now pulse activity is compact, navigable, and responsive", async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  state.baselinesStatus = 200;
  state.baselines = [
    ...Array.from({ length: 36 }, () => ({ type: "metric", confident: true })),
    ...Array.from({ length: 12 }, () => ({ type: "metric", confident: false })),
    ...Array.from({ length: 24 }, () => ({ type: "trace", confident: true })),
  ];
  await page.setViewportSize({ width: 1440, height: 1000 });
  await openAuthenticated(page, "/now");
  const pulse = page.getByRole("region", { name: "Agent pulse" });
  await expect(pulse.getByRole("heading", { name: "Signal activity" })).toBeVisible();
  await expect(pulse.getByText("What the agent has learned and recorded")).toBeVisible();
  await expect(pulse.getByRole("link", { name: "Agent overview" })).toHaveAttribute("href", "/agent");
  await expect(pulse.getByRole("link", { name: "Logs 124 patterns" })).toHaveAttribute("href", "/agent/logs");
  await expect(pulse.getByRole("link", { name: "Metrics 48 signals 36 ready" })).toHaveAttribute("href", "/agent/metrics");
  await expect(pulse.getByRole("link", { name: "Traces 24 signals 24 ready" })).toHaveAttribute("href", "/agent/traces");
  await expect(pulse.getByRole("link", { name: "Shadow 28 events" })).toHaveAttribute("href", "/agent/decisions?tab=shadow");
  await expect(pulse.getByRole("link", { name: "Detect 42 events" })).toHaveAttribute("href", "/agent/decisions?tab=detect");
  expect(await pulse.locator("div.grid").first().evaluate((element) => getComputedStyle(element).gridTemplateColumns.split(" ").length)).toBe(5);
  await expect(pulse.getByText("Agent mode", { exact: true })).toHaveCount(0);
  await expect(pulse.getByText("Configured AI model", { exact: true })).toHaveCount(0);
  await expect(pulse.getByText("team-models/production-reasoning-model-with-extended-version-2026-10", { exact: true })).toHaveCount(0);
  await pulse.scrollIntoViewIfNeeded();
  await expectNoHorizontalOverflow(page);
  await pulse.screenshot({ path: path.join(screenshotDir, "now-pulse-desktop.png"), animations: "disabled" });

  await page.setViewportSize({ width: 390, height: 844 });
  await pulse.scrollIntoViewIfNeeded();
  await expectNoHorizontalOverflow(page);
  expect(await pulse.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true);
  const pulseGrids = pulse.locator("div.grid");
  expect(await pulseGrids.nth(1).evaluate((element) => getComputedStyle(element).gridTemplateColumns.split(" ").length)).toBe(3);
  expect(await pulseGrids.nth(2).evaluate((element) => getComputedStyle(element).gridTemplateColumns.split(" ").length)).toBe(2);
  await page.screenshot({ path: path.join(screenshotDir, "now-pulse-mobile.png"), fullPage: true, animations: "disabled" });

  await page.setViewportSize({ width: 1440, height: 1000 });
  state.status = { patterns: 0, dirty: false, shadow_events: 0, detect_events: 0 };
  state.baselines = [];
  await page.reload();
  for (const [name, href] of [
    ["Logs 0 patterns", "/agent/logs"],
    ["Metrics 0 signals", "/agent/metrics"],
    ["Traces 0 signals", "/agent/traces"],
    ["Shadow 0 events", "/agent/decisions?tab=shadow"],
    ["Detect 0 events", "/agent/decisions?tab=detect"],
  ]) {
    await expect(pulse.getByRole("link", { name })).toHaveAttribute("href", href);
  }

  state.baselinesStatus = 403;
  await page.reload();
  await expect(pulse.getByRole("link", { name: "Enterprise license" })).toBeVisible();
  await expect(pulse.getByRole("link", { name: "Logs 0 patterns" })).toBeVisible();
  await expect(pulse.getByRole("link", { name: "Metrics 0 signals" })).toHaveCount(0);
  await expect(pulse.getByRole("link", { name: "Traces 0 signals" })).toHaveCount(0);
  expect(await pulse.locator("div.grid").first().evaluate((element) => getComputedStyle(element).gridTemplateColumns.split(" ").length)).toBe(3);
  await pulse.screenshot({ path: path.join(screenshotDir, "now-pulse-oss-locked-desktop.png"), animations: "disabled" });

  state.baselinesStatus = 503;
  await page.reload();
  await expect(pulse.getByText("Couldn't load metric and trace activity")).toBeVisible();
  await expect(pulse.getByRole("link", { name: "Enterprise license" })).toHaveCount(0);
  await expect(pulse.getByRole("link", { name: "Logs 0 patterns" })).toBeVisible();

  await page.setViewportSize({ width: 390, height: 844 });
  state.agentConfig.enable = false;
  await page.reload();
  await expect(pulse.getByText("Agent is disabled")).toBeVisible();
  await expect(pulse.getByRole("link", { name: /Logs|Metrics|Traces|Shadow|Detect/ })).toHaveCount(0);
  await expectNoHorizontalOverflow(page);
  await pulse.screenshot({ path: path.join(screenshotDir, "now-pulse-off-mobile.png"), animations: "disabled" });
});

test("overview heatmap wraps many services without widening the page", async ({ page }, testInfo) => {
  const snapshot = liveSnapshot();
  const sample = (snapshot.services as Array<Record<string, unknown>>)[0];
  const names = Array.from({ length: 36 }, (_, index) =>
    `service-${String(index).padStart(2, "0")}-${"longproductionname".repeat(6)}`);
  const services = names.map((service) => ({ ...sample, service, domain: "Ungrouped" }));
  snapshot.services = services;
  snapshot.coverage = { total_services: 36, observed_services: 36, partial: false };
  snapshot.facets = { pressure: 36 };
  const state = await installApi(page, snapshot);
  const measurements = [];

  for (const scenario of ["ungrouped", "grouped", "no-source"]) {
    const grouped = scenario === "grouped";
    state.health = { ...snapshot,
      ...(scenario === "no-source" ? {
        capabilities: emptySnapshot().capabilities,
        coverage: { total_services: 36, observed_services: 0, partial: true },
        facets: { unknown: 36 },
      } : {}),
      services: services.map((service, index) => ({
      ...service, domain: grouped ? `domain-${index % 4}-${"longdomainname".repeat(6)}` : "Ungrouped",
      ...(scenario === "no-source" ? {
        active_incidents: null, severity: "unknown",
        logs: { matched_logs: 0, unique_patterns: 0, new_patterns: 0, unknown_patterns: 0, spiking_patterns: 0, severity_counts: {} },
        availability: { logs: { state: "not_configured" } },
      } : {}),
    })) };
    for (const width of [1440, 1024, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 900 });
      await openAuthenticated(page, "/agent?view=services");
      const main = page.locator("main.agent-overview");
      const canvas = page.getByTestId("service-health-domains");
      const tiles = canvas.getByRole("button", { name: anyTile });
      await expect(tiles).toHaveCount(36);
      await expectNoHorizontalOverflow(page);
      const widths = await page.locator("html, body, #main, main.agent-overview, .agent-overview-content, .heatmap-canvas, .heatmap-canvas > section, .heatmap-grid").evaluateAll((elements) =>
        elements.map((element) => ({
          element: element.className || element.tagName,
          scrollWidth: element.scrollWidth,
          clientWidth: element.clientWidth,
        })));
      measurements.push({ scenario, width, widths });
      console.log(JSON.stringify({ scenario, width, widths }));
      for (const measurement of widths) {
        expect(measurement.scrollWidth, `${width}px ${measurement.element}`).toBeLessThanOrEqual(measurement.clientWidth);
      }
      const last = canvas.getByRole("button", { name: tileName(names[35]) });
      await last.scrollIntoViewIfNeeded();
      await expect(last).toBeInViewport();
      await last.focus();
      await last.press("Enter");
      await expect(page.getByRole("dialog", { name: names[35], exact: true })).toBeVisible();
      await page.keyboard.press("Escape");
      expect(await main.evaluate((element) => element.scrollLeft)).toBe(0);
      for (const tile of await tiles.all()) {
        expect(await tile.locator("h4").evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true);
      }
      await page.getByRole("button", { name: "List view", exact: true }).click();
      expect(await main.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true);
      expect(await canvas.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true);
      await page.getByRole("button", { name: "Grid view", exact: true }).click();
      if (width === 1440 || width === 390) {
        await tiles.first().scrollIntoViewIfNeeded();
        await page.getByRole("heading", { name: "Service Heatmap", exact: true }).scrollIntoViewIfNeeded();
        await page.screenshot({ path: capturePath("agent-overview", width, "dark", scenario) });
      }
    }
  }
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(page.getByRole("tabpanel").getByRole("heading", { name: "Service Heatmap", exact: true })).toHaveCount(1);
  await testInfo.attach("layout-measurements", { body: JSON.stringify(measurements, null, 2), contentType: "application/json" });
});

test("no-source preview is labeled, isolated, and responsive", async ({ page }) => {
  await installApi(page, emptySnapshot());
  await page.setViewportSize({ width: 1440, height: 1000 });
  await openAuthenticated(page, "/agent?view=services");
  const preview = page.getByTestId("service-health-preview");
  const topologyHeading = page.getByRole("heading", { name: "Service dependencies" });
  const topologyRegion = page.getByRole("region", { name: "Service dependencies" });
  await expect(preview.getByText("Example preview - sample data")).toBeVisible();
  await expect(topologyHeading).toBeVisible();
  await expect(topologyRegion.getByText("Configured")).toHaveCount(0);
  await expect(page.getByRole("listitem", { name: "checkout depends on database" })).toBeVisible();
  const previewBox = await preview.boundingBox();
  const topologyBox = await topologyHeading.boundingBox();
  expect(topologyBox!.y).toBeGreaterThan(previewBox!.y + previewBox!.height);
  await expect(page.getByTestId("service-health-coverage-summary")).toContainText("0 with data");
  await expect(page.getByTestId("service-health-preview").getByRole("link")).toHaveCount(0);
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "no-source-desktop.png"), fullPage: true });

  await page.setViewportSize({ width: 390, height: 844 });
  await expect(preview.getByText("Example preview - sample data")).toBeVisible();
  await expectNoHorizontalOverflow(page);
  await expect(page.getByRole("heading", { name: "Agent Overview", exact: true })).toBeVisible();
  await page.screenshot({ path: path.join(screenshotDir, "no-source-mobile.png"), fullPage: true });
});

test("live OSS evidence supports mode, facet, domain drill-down, and service navigation", async ({ page }) => {
  await installApi(page, liveSnapshot());
  await openAuthenticated(page, "/agent?view=services");
  await expect(page.getByRole("button", { name: tileName("catalog") })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Service Heatmap", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Service dependencies" })).toBeVisible();
  await expect(page.getByRole("button", { name: "catalog, Normal" })).toBeVisible();
  await expect(page.getByRole("button", { name: "payments-database-with-a-long-production-name, No health data" })).toBeVisible();
  await expect(page.getByText("Impact based on combined evidence")).toHaveCount(0);
  await expect(page.getByText("Patterns + incidents")).toHaveCount(0);
  await page.getByRole("heading", { name: "Service Heatmap", exact: true }).scrollIntoViewIfNeeded();
  await expect(page.getByRole("button", { name: tileName("catalog") })).toBeInViewport();
  await expect(page.getByRole("heading", { name: "Lifetime totals" })).not.toBeVisible();
  await page.screenshot({ path: path.join(screenshotDir, "live-grid-desktop.png"), fullPage: true });
  const checkoutTile = page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") });
  await checkoutTile.click();
  let dialog = page.getByRole("dialog", { name: "checkout-service-with-a-long-production-name" });
  await expect(dialog.getByText("Log events")).toBeVisible();
  await expect(dialog.getByText("Active incidents")).toBeVisible();
  await expect(dialog.getByRole("tab", { name: "Signals" })).toHaveCount(0);
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  const desktopPanel = await dialog.locator("aside").boundingBox();
  expect(desktopPanel!.width).toBeGreaterThanOrEqual(680);
  expect(desktopPanel!.width).toBeLessThanOrEqual(760);
  await page.screenshot({ path: path.join(screenshotDir, "oss-detail-dark.png"), fullPage: true });
  await page.setViewportSize({ width: 390, height: 844 });
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  await expect(dialog.getByRole("button", { name: "Expand panel" })).toHaveCount(0);
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "oss-detail-mobile-dark.png"), fullPage: true });
  const openService = dialog.getByRole("link", { name: "Open service" });
  const closePanel = dialog.getByRole("button", { name: "Close panel" });
  await openService.focus();
  await page.keyboard.press("Tab");
  await expect(closePanel).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(openService).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(checkoutTile).toBeFocused();
  await expect(page.getByTestId("service-topology-strip")).toBeVisible();
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "live-grid-mobile.png"), fullPage: true });
  await page.setViewportSize({ width: 1280, height: 900 });
  const lightSwitch = page.getByRole("button", { name: "Switch to light theme" });
  if (await lightSwitch.isVisible()) await lightSwitch.click();
  await expect(page.getByTestId("service-health-domains")).toHaveCSS("background-color", "rgb(255, 255, 255)");
  await expect.poll(async () => page.getByRole("button", { name: tileName("catalog") }).evaluate((element) => {
    const canvas = document.createElement("canvas");
    canvas.width = 1; canvas.height = 1;
    const context = canvas.getContext("2d")!;
    context.fillStyle = getComputedStyle(element).backgroundColor;
    context.fillRect(0, 0, 1, 1);
    return Math.min(...Array.from(context.getImageData(0, 0, 1, 1).data).slice(0, 3));
  })).toBeGreaterThan(220);
  await page.screenshot({ path: path.join(screenshotDir, "live-grid-light.png"), fullPage: true });
  await expect(page.getByTestId("service-health-preview")).toHaveCount(0);
  await page.getByLabel("Health state").selectOption("pressure");
  await expect(page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") })).toBeVisible();
  await expect(page.getByText("Log events")).toBeVisible();
  await page.getByLabel("Show data").selectOption("incidents");
  await expect(page.getByText("Active incidents")).toBeVisible();
  await expect(page.getByText("Log events")).toHaveCount(0);
  await page.getByRole("button", { name: "List view" }).click();
  await page.getByRole("searchbox", { name: "Find a service" }).fill("checkout");
  await page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).click();
  dialog = page.getByRole("dialog", { name: "checkout-service-with-a-long-production-name" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByText("Log events")).toBeVisible();
  await expect(dialog.getByText("Active incidents")).toBeVisible();
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  await page.screenshot({ path: path.join(screenshotDir, "oss-detail-light.png"), fullPage: true });
  await page.setViewportSize({ width: 390, height: 844 });
  await expectPanelWithinViewport(page);
  const mobilePanel = await dialog.locator("aside").boundingBox();
  expect(mobilePanel!.width).toBe(390);
  expect(mobilePanel!.height).toBe(844);
  await expectPanelLayout(page);
  await expect(page.getByRole("button", { name: "Close panel" })).toBeInViewport();
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "oss-detail-mobile-light.png"), fullPage: true });
  await page.getByRole("link", { name: "Open service" }).click();
  await expect(page).toHaveURL(/\/agent\/services\/checkout-service-with-a-long-production-name$/);
});

test("partial topology scrolls on mobile and supports keyboard activation", async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  state.topology = {
    availability: "partial",
    provenance: ["operator_config"],
    nodes: [
      { service: "catalog" },
      { service: "checkout-service-with-a-long-production-name" },
      { service: "payments-database-with-a-long-production-name" },
      { service: "worker-without-a-current-health-snapshot" },
    ],
    edges: [
      { service: "checkout-service-with-a-long-production-name", depends_on: "catalog", source: "operator_config" },
      { service: "checkout-service-with-a-long-production-name", depends_on: "payments-database-with-a-long-production-name", source: "operator_config" },
    ],
    omitted_nodes: 2,
    omitted_edges: 3,
  };
  await page.setViewportSize({ width: 390, height: 844 });
  await openAuthenticated(page, "/agent?view=services");

  const strip = page.getByTestId("service-topology-strip");
  await expect(strip).toBeVisible();
  await expect(strip).toHaveAttribute("aria-label", /scroll horizontally/);
  await expect(page.getByText("Some data is missing")).toBeVisible();
  await expect(page.getByTestId("service-topology-omitted")).toHaveText("2 services and 3 relationships omitted.");
  expect(await strip.evaluate((element) => element.scrollWidth > element.clientWidth)).toBe(true);
  await strip.evaluate((element) => { element.scrollLeft = element.scrollWidth; });
  expect(await strip.evaluate((element) => element.scrollLeft)).toBeGreaterThan(0);
  await expectNoHorizontalOverflow(page);

  const matched = page.getByRole("button", { name: "catalog, Normal" });
  await matched.focus();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("dialog", { name: "catalog" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(matched).toBeFocused();

  const unmatched = page.getByRole("button", { name: "worker-without-a-current-health-snapshot, No health data" });
  await unmatched.focus();
  await page.keyboard.press("Enter");
  await expect(page.getByTestId("service-topology-announcement")).toHaveText("worker-without-a-current-health-snapshot has no health data right now.");
  await page.screenshot({ path: path.join(screenshotDir, "topology-partial-mobile.png"), fullPage: true });
});

for (const status of [401, 403]) test(`topology refetch fails closed after a ${status} response`, async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  state.topology = {
    availability: "partial",
    provenance: ["operator_config"],
    nodes: [
      { service: "catalog" },
      { service: "checkout-service-with-a-long-production-name" },
      { service: "worker-without-a-current-health-snapshot" },
    ],
    edges: [
      { service: "checkout-service-with-a-long-production-name", depends_on: "catalog", source: "operator_config" },
    ],
    omitted_nodes: 2,
    omitted_edges: 3,
  };
  await openAuthenticated(page, "/agent?view=services");

  await expect(page.getByRole("listitem", { name: "checkout-service-with-a-long-production-name depends on catalog" })).toBeVisible();
  await expect(page.getByText("Configured")).toHaveCount(0);
  await expect(page.getByTestId("service-topology-omitted")).toHaveText("2 services and 3 relationships omitted.");
  if (status === 403) {
    await page.getByRole("button", { name: "worker-without-a-current-health-snapshot, No health data" }).press("Enter");
    await expect(page.getByTestId("service-topology-announcement")).toHaveText("worker-without-a-current-health-snapshot has no health data right now.");
  }

  state.topologyStatus = status;
  await page.waitForTimeout(15_100);
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));

  await expect(page.getByRole("alert")).toHaveText("Your role does not allow the service map. Ask an admin for access.");
  await expect(page.getByTestId("service-topology-strip")).toHaveCount(0);
  await expect(page.getByText("Configured")).toHaveCount(0);
  await expect(page.getByTestId("service-topology-omitted")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Retry" })).toHaveCount(0);
  await expect(page.getByTestId("service-topology-announcement")).toHaveCount(0);
  await expect(page.getByText("private topology policy")).toHaveCount(0);
  expect(state.topologyRequests).toBe(2);
  await page.waitForTimeout(500);
  expect(state.topologyRequests).toBe(2);
});

test("transient topology refetch retains the cached graph with warning and Retry", async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  await openAuthenticated(page, "/agent?view=services");
  const relationship = page.getByRole("listitem", { name: "checkout-service-with-a-long-production-name depends on catalog" });
  await expect(relationship).toBeVisible();

  state.topologyStatus = 503;
  await page.waitForTimeout(15_100);
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));

  await expect(page.getByText("Showing saved topology. Refresh failed.")).toBeVisible();
  await expect(relationship).toBeVisible();
  await expect(page.getByRole("button", { name: "Retry" })).toBeVisible();
  await expect(page.getByText("private topology policy")).toHaveCount(0);
  expect(state.topologyRequests).toBe(2);
});

test("initial restricted and not-configured topology states remain honest", async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  state.topologyStatus = 403;
  await openAuthenticated(page, "/agent?view=services");
  await expect(page.getByRole("alert")).toHaveText("Your role does not allow the service map. Ask an admin for access.");
  await expect(page.getByRole("button", { name: "Retry" })).toHaveCount(0);
  await expect(page.getByText("private topology policy")).toHaveCount(0);

  state.topologyStatus = 200;
  state.topology = { availability: "not_configured", provenance: [], nodes: [], edges: [] };
  await page.reload();
  await expect(page.getByText("No service dependencies are configured.")).toBeVisible();
  await expect(page.getByTestId("service-topology-strip")).toHaveCount(0);
});

test("Enterprise evidence is removed and announced when entitlement disappears", async ({ page }) => {
  const state = await installApi(page, enterpriseSnapshot());
  await page.setViewportSize({ width: 1280, height: 900 });
  await openAuthenticated(page, "/agent?view=services");
  const dataMode = page.getByLabel("Show data");
  await expect(dataMode.getByRole("option", { name: "Latency P99" })).toHaveCount(1);
  await expect(dataMode.getByRole("option", { name: "Regression" })).toHaveCount(1);
  await expect(dataMode.getByRole("option", { name: "Apdex" })).toHaveCount(0);
  await dataMode.selectOption("latency");
  const healthState = page.getByLabel("Health state");
  await healthState.selectOption("regressing");
  await expect(page.getByText("284.5 ms")).toBeVisible();
  await page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText(/Confidence 91%/)).toBeVisible();
  await expect(dialog.getByText(/Latency P99.*POST \/checkout/)).toBeVisible();
  await expect(dialog).not.toContainText("learned-adverse-z-v1");
  await expect(dialog).not.toContainText("learned:metrics:latency_p99");
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  const collapsedBox = await dialog.locator("aside").boundingBox();
  expect(collapsedBox!.width).toBeGreaterThanOrEqual(680);
  expect(collapsedBox!.width).toBeLessThanOrEqual(760);
  await page.screenshot({ path: path.join(screenshotDir, "enterprise-detail-dark.png"), fullPage: true });
  await dialog.getByRole("button", { name: "Expand panel" }).click();
  const expandedBox = await dialog.locator("aside").boundingBox();
  expect(expandedBox!.width).toBeGreaterThan(collapsedBox!.width + 200);
  await expect(dialog.getByRole("button", { name: "Collapse panel" })).toBeVisible();
  await dialog.getByRole("tab", { name: "Signals" }).click();
  await dialog.locator("details").filter({ hasText: "Latency P99" }).locator("summary").click();
  await expect(dialog.getByText("latency_p99")).toBeVisible();
  await expect(dialog.getByText("Prometheus").first()).toBeVisible();
  await dialog.getByRole("button", { name: "Collapse panel" }).click();
  await dialog.getByRole("button", { name: "Close panel" }).click();
  const lightSwitch = page.getByRole("button", { name: "Switch to light theme" });
  if (await lightSwitch.isVisible()) await lightSwitch.click();
  await page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).click();
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  await page.screenshot({ path: path.join(screenshotDir, "enterprise-detail-light.png"), fullPage: true });

  const refreshed = enterpriseSnapshot();
  const refreshedServices = refreshed.services as Array<Record<string, unknown>>;
  refreshedServices[0] = { ...refreshedServices[0], active_incidents: 3 };
  state.health = refreshed;
  await page.getByRole("button", { name: "Refresh service health" }).evaluate((element) => (element as HTMLButtonElement).click());
  await dialog.getByRole("tab", { name: "Overview" }).click();
  await expect(dialog.getByText("3", { exact: true })).toBeVisible();
  await expect(dialog.getByText("No Versus incident")).toHaveCount(0);

  state.health = liveSnapshot();
  await page.getByRole("button", { name: "Refresh service health" }).evaluate((element) => (element as HTMLButtonElement).click());
  await expect(dataMode).toHaveValue("combined");
  await expect(healthState).toHaveValue("all");
  await expect(page.getByText("Premium Service Health data is no longer available. Showing All data and all services.")).toBeAttached();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(dataMode.getByRole("option", { name: "Latency P99" })).toHaveCount(0);
  await expect(page.getByText("284.5 ms")).toHaveCount(0);
  await expect(page.getByText("No Versus incident")).toHaveCount(0);
  await expect(page.getByText("POST /checkout")).toHaveCount(0);

  await page.setViewportSize({ width: 390, height: 844 });
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "license-loss-mobile.png"), fullPage: true });
});

test("stale and missing evidence stays explicitly unavailable in both themes", async ({ page }) => {
  await installApi(page, staleSnapshot());
  await page.setViewportSize({ width: 1280, height: 900 });
  await openAuthenticated(page, "/agent?view=services");
  await page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("Stale").first()).toBeVisible();
  await expect(dialog.getByText("82 / 100")).toHaveCount(0);
  await expect(dialog.getByText(/Heuristic confidence/)).toHaveCount(0);
  await expect(dialog.getByText("No Versus incident")).toHaveCount(0);
  await dialog.getByRole("tab", { name: "Signals" }).click();
  await expect(dialog.locator("summary").getByText("No recent data")).toBeVisible();
  await expectPanelLayout(page);
  await page.screenshot({ path: path.join(screenshotDir, "stale-missing-detail-dark.png"), fullPage: true });
  await dialog.getByRole("button", { name: "Close panel" }).click();
  const lightSwitch = page.getByRole("button", { name: "Switch to light theme" });
  if (await lightSwitch.isVisible()) await lightSwitch.click();
  await page.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).click();
  await expectPanelWithinViewport(page);
  await expectPanelLayout(page);
  await page.screenshot({ path: path.join(screenshotDir, "stale-missing-detail-light.png"), fullPage: true });
});

test("overview shows one tab panel at a time at desktop and phone widths", async ({ page }) => {
  await installApi(page, liveSnapshot());
  await openAuthenticated(page, "/agent");
  const tabs = page.getByRole("tablist", { name: "Overview views" });
  await expect(tabs).toBeVisible();
  await expect(tabs.getByRole("tab")).toHaveText(["Activity", "Services", "Learning"]);
  await expect(tabs.getByRole("tab", { name: "Activity", exact: true })).toHaveAttribute("aria-selected", "true");
  await expect(page.getByRole("heading", { name: "Agent Activity", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Agent Activity", exact: true }).locator("svg")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Service Heatmap", exact: true })).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Learning", exact: true })).toHaveCount(0);
  await expect(page.getByText("Checkout requests are timing out")).toBeVisible();
  await expect(page.getByText("Learning and activity history")).toHaveCount(0);
  await expect(page.locator("main .card")).toHaveCount(0);
  await page.screenshot({ path: path.join(screenshotDir, "activity-desktop.png"), fullPage: true });

  await tabs.getByRole("tab", { name: "Activity", exact: true }).focus();
  await page.keyboard.press("ArrowRight");
  await expect(page).toHaveURL(/view=services/);
  await expect(page.getByRole("heading", { name: "Service Heatmap", exact: true })).toBeVisible();
  await page.keyboard.press("ArrowRight");
  await expect(page).toHaveURL(/view=learning/);
  await expect(tabs.getByRole("tab", { name: "Learning", exact: true })).toBeFocused();
  await expect(page.getByRole("heading", { name: "Learning", exact: true }).locator("svg")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Agent Activity", exact: true })).toHaveCount(0);
  await page.screenshot({ path: path.join(screenshotDir, "learning-desktop.png"), fullPage: true });
  await tabs.getByRole("tab", { name: "Activity", exact: true }).click();
  await expect(page).not.toHaveURL(/view=/);

  await page.setViewportSize({ width: 390, height: 844 });
  await expect(tabs).toBeVisible();
  await expect(page.getByRole("heading", { name: "Agent Activity", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Service Heatmap", exact: true })).toHaveCount(0);
  await expectNoHorizontalOverflow(page);
  await page.screenshot({ path: path.join(screenshotDir, "activity-mobile.png"), fullPage: true });

  await tabs.getByRole("tab", { name: "Learning", exact: true }).click();
  await expect(page).toHaveURL(/view=learning/);
  await expect(page.getByRole("heading", { name: "Frequent log patterns" })).toBeVisible();
  await expect(page.getByRole("link", { name: "checkout request timed out after <*> ms", exact: true })).toBeVisible();
  await expectNoHorizontalOverflow(page);
  await expect(page.locator("td[data-label='Sightings']").first()).toBeInViewport();
  await page.screenshot({ path: path.join(screenshotDir, "learning-mobile.png"), fullPage: true });

  await tabs.getByRole("tab", { name: "Services", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Service Heatmap", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Agent Activity", exact: true })).toHaveCount(0);
});

test("Service Health timing saves through the settings API", async ({ page }) => {
  const state = await installApi(page, liveSnapshot());
  await openAuthenticated(page, "/settings?tab=tuning");
  const panel = page.getByRole("region", { name: "Service Health timing" });
  const inputs = panel.getByRole("spinbutton");
  await expect(inputs).toHaveCount(2);
  await page.screenshot({ path: path.join(screenshotDir, "timing-settings-desktop.png"), fullPage: true });
  await inputs.nth(0).fill("90");
  await inputs.nth(1).fill("600");
  await panel.getByRole("button", { name: "Save", exact: true }).click();
  await expect(page.getByText("Service Health timing saved")).toBeVisible();
  expect(state.patchBodies).toEqual([{ interval_seconds: 90, window_seconds: 600, revision: 0 }]);
});
for (const theme of ["light", "dark"] as const) for (const width of [1440, 390]) {
  test(`Services tab heatmap passes axe with incomplete data and the unmatched-signal bucket ${width} ${theme}`, async ({ page }) => {
    test.skip(axeScript() === "", AXE_MISSING);
    const snapshot = liveSnapshot();
    const services = snapshot.services as Array<Record<string, unknown>>;
    snapshot.services = [...services, {
      ...services[1], service: "_unknown", domain: "Unknown", severity: "unknown",
      logs: { ...(services[1].logs as Record<string, unknown>), service: "_unknown" },
    }];
    snapshot.coverage = { total_services: 3, observed_services: 2, partial: true };
    await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
    await installApi(page, snapshot);
    await page.setViewportSize({ width, height: 900 });
    await openAuthenticated(page, "/agent?view=services");
    const panel = page.getByRole("tabpanel");
    await expect(panel.getByRole("heading", { name: "Service Heatmap", exact: true })).toBeVisible();
    await expect(page.getByRole("button", { name: "Incomplete data", exact: true })).toBeVisible();
    await expect(panel.getByRole("button", { name: tileName("No service found") })).toBeVisible();
    await expect(panel.getByText("_unknown", { exact: true })).toHaveCount(0);
    // Hover deepens the tile tint, the lowest contrast its labels get.
    await panel.getByRole("button", { name: tileName("checkout-service-with-a-long-production-name") }).hover();
    expect(await seriousAxeFindings(page, '[role="tabpanel"]')).toEqual([]);
    await page.screenshot({ path: capturePath("agent-overview", width, theme, "services-axe"), fullPage: true });
  });
}
