// Logs header and drawer browser acceptance (the contract that replaced the
// older Follow / chip-row / "Load earlier" header).
//
// Proves the header and drawer contract at 1440, 1024 and 390 in both themes,
// plus the earlier log checks that still hold on the current markup: honest
// first paint, ended and stopped reads,
// the Live dot and reduced motion, Jump to latest only while scrolled up, a
// row Logs paint under 300ms, the drawer Preparing content, zero-crash copy,
// pager rules and the Issues subject.
//
// Evidence classes:
//   live    — the real versus + fakekube stack started by
//             the harness's Kubernetes visual seed for this spec.
//   fixture — an in-page SSE stream (quiet/limit/ended/bulk), a route-forced
//             /sync report, a delayed describe, or the controller's exact 403
//             refusal for a caller without infrastructure:view, because fakekube
//             always writes live lines, a real cluster cannot be held in every
//             sync state on demand, and a community gateway session always holds
//             the permission. Fixture captures are labelled in the run summary.
//
// Captures use the shared capturePath helper (HARNESS_IMAGES_DIR). No product
// edit, no /tmp, no one-off Playwright config.
import { expect, test, type APIRequestContext, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp, signInWithGatewaySecret } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

const cluster = process.env.E2E_LIVE_LOGS_CLUSTER || "live-logs";
const controlURL = process.env.E2E_LIVE_LOGS_CONTROL_URL || "";
const longPod = process.env.E2E_LIVE_LOGS_LONG_POD || "checkout-orchestrator-canary-rollout-verification-worker-2026-10-26";
const bulkDeployment = process.env.E2E_LIVE_LOGS_BULK_DEPLOYMENT || "bulk-app";

const viewports = [
  { name: "desktop", width: 1440, height: 900 },
  { name: "tablet", width: 1024, height: 900 },
  { name: "mobile", width: 390, height: 844 },
] as const;
const themes = ["dark", "light"] as const;
type Theme = (typeof themes)[number];
type Viewport = (typeof viewports)[number];

type SseMode = "quiet" | "limit" | "ended" | "bulk" | "error";

const checksFile = path.join(harnessResultsDir(), "kubernetes-live-checks.jsonl");
fs.mkdirSync(harnessResultsDir(), { recursive: true });

function record(item: string, viewport: number, theme: string, check: string, pass: boolean, detail: unknown) {
  fs.appendFileSync(checksFile, `${JSON.stringify({ item, viewport, theme, check, pass, detail })}\n`);
}

/** Soft check: records the result and keeps the test running to gather all findings. */
function soft(item: string, viewport: number, theme: string, check: string, pass: boolean, detail: unknown) {
  record(item, viewport, theme, check, pass, detail);
  expect.soft(pass, `${item} / ${check}: ${JSON.stringify(detail)}`).toBe(true);
}

const openContexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const context of openContexts.splice(0)) await context.close().catch(() => {});
});
test.setTimeout(240_000);

async function newPage(browser: Browser, viewport: Viewport, theme: Theme, fixtures: Record<string, SseMode> = {}): Promise<Page> {
  const context = await browser.newContext({
    viewport: { width: viewport.width, height: viewport.height },
    colorScheme: theme,
  });
  openContexts.push(context);
  const page = await context.newPage();
  await page.emulateMedia({ colorScheme: theme });
  await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  // Deterministic first-paint states. fakekube always writes live lines, so a
  // quiet, limit or ended container can only be exercised with a controlled
  // SSE body. The patch matches only the named Pod's log stream.
  if (Object.keys(fixtures).length) {
    await page.addInitScript((mapping) => {
      const originalFetch = window.fetch.bind(window);
      window.fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
        const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
        const match = Object.entries(mapping as Record<string, string>).find(([subject]) => url.includes(`/${subject}/logs/stream`));
        if (!match) return originalFetch(input, init);
        const mode = match[1];
        if (mode === "error") return new Response(JSON.stringify({ error: "Log read unavailable in this controlled fixture." }), { status: 403, headers: { "Content-Type": "application/json" } });
        // Counting starts here, not on the network: this fixture answers the
        // stream itself, so a Playwright request listener cannot see it.
        const counter = window as Window & { __liveLogsFixtureStreams?: number };
        counter.__liveLogsFixtureStreams = (counter.__liveLogsFixtureStreams ?? 0) + 1;
        const encoder = new TextEncoder();
        const timers: Array<ReturnType<typeof setTimeout> | ReturnType<typeof setInterval>> = [];
        let closed = false;
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            const send = (event: string, payload: unknown) => {
              if (closed) return;
              controller.enqueue(encoder.encode(`event: ${event}\ndata: ${JSON.stringify(payload)}\n\n`));
            };
            const heartbeat = () => send("heartbeat", {});
            if (mode === "quiet") {
              heartbeat();
              timers.push(setInterval(heartbeat, 1000));
            } else if (mode === "limit") {
              heartbeat();
              timers.push(setTimeout(() => send("limit", { reason: "bytes", message: "Too many logs to show at once" }), 700));
            } else if (mode === "ended") {
              heartbeat();
              timers.push(setTimeout(() => send("end", { reason: "complete" }), 700));
            } else {
              const now = Date.now();
              for (let index = 0; index < 300; index++) {
                send("line", {
                  text: `fixture scroll line ${String(index).padStart(3, "0")}`,
                  container: "app",
                  timestamp: new Date(now - (300 - index) * 1000).toISOString(),
                  sequence: index + 1,
                  ordinal: index + 1,
                });
              }
              let index = 300;
              timers.push(setInterval(() => {
                index++;
                send("line", {
                  text: `fixture scroll line ${String(index).padStart(3, "0")}`,
                  container: "app",
                  timestamp: new Date().toISOString(),
                  sequence: index,
                  ordinal: index,
                });
              }, 1000));
            }
          },
          cancel() {
            closed = true;
            for (const timer of timers) { clearTimeout(timer); clearInterval(timer); }
          },
        });
        return new Response(body, {
          status: 200,
          headers: { "Content-Type": "text/event-stream", "Cache-Control": "no-store" },
        });
      };
    }, fixtures);
  }
  return page;
}

async function openKubernetes(page: Page, view = "overview") {
  await openApp(page, `/agent/kubernetes?cluster=${encodeURIComponent(cluster)}&view=${view}`);
  await expect(page.getByRole("tablist", { name: "Kubernetes views", exact: true })).toBeVisible({ timeout: 60_000 });
}

async function verifyThemeAndQuietPage(page: Page, theme: Theme) {
  await expect.poll(() => page.locator("html").getAttribute("data-theme")).toBe(theme === "light" ? "light" : null);
  const bodyText = await page.locator("body").innerText();
  expect(bodyText).not.toMatch(/Session expired|Sign in to continue|Unhandled Runtime Error/i);
  expect(bodyText).not.toMatch(/No log lines in the selected time/i);
  expect(bodyText).not.toMatch(/\bundefined\b/);
}

async function saveCapture(page: Page, surface: string, viewport: number, theme: Theme, state: string) {
  await verifyThemeAndQuietPage(page, theme);
  // Acceptance 5: no dot separator in any stat line. Scan the rendered page
  // on every capture, so a stray separator cannot slip through one state.
  const dotLines = (await page.locator("body").innerText())
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line.includes("·"));
  soft("no-dot-separator", viewport, theme, `no dot separator in ${surface}/${state}`, dotLines.length === 0, dotLines.slice(0, 4));
  const out = capturePath(surface, viewport, theme, state);
  await page.screenshot({ path: out, fullPage: false, animations: "disabled" });
  return out;
}

function viewTab(page: Page, label: string) {
  return page.getByRole("tablist", { name: "Kubernetes views", exact: true }).getByRole("tab", { name: label, exact: true });
}

async function selectView(page: Page, label: string) {
  const tab = viewTab(page, label);
  await tab.click();
  await expect(tab).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("#kubernetes-view-panel")).toBeVisible();
}

function drawer(page: Page) {
  return page.getByRole("dialog", { name: "Details panel" });
}

function fullLogSlot(page: Page) {
  return drawer(page).locator('.resource-log-slot[data-full="true"]');
}

function compactLogSlot(page: Page) {
  return drawer(page).locator('.resource-log-slot[data-full="false"]');
}

function podLogs(page: Page) {
  return fullLogSlot(page).getByRole("region", { name: "Pod logs", exact: true });
}

function workloadLogs(page: Page) {
  return fullLogSlot(page).getByRole("region", { name: "Workload live logs", exact: true });
}

function logOutput(page: Page) {
  return fullLogSlot(page).locator('pre[aria-label="Pod log output"], pre[aria-label="Workload log output"]').first();
}

async function openPodLogs(page: Page, pod: string) {
  await selectView(page, "Nodes");
  const allNodes = page.getByRole("button", { name: "All nodes", exact: true });
  if (await allNodes.isVisible().catch(() => false)) await allNodes.click();
  const nodeButton = page.getByRole("button", { name: "View pods on node-a", exact: true });
  await expect(nodeButton).toBeVisible({ timeout: 30_000 });
  await nodeButton.click();
  const row = page.locator('[role="listitem"]').filter({ has: page.locator(`span[title="${pod}"]`) }).first();
  await expect(row).toBeVisible({ timeout: 30_000 });
  await row.getByRole("button", { name: `Logs for ${pod}`, exact: true }).click();
  await expect(drawer(page)).toBeVisible({ timeout: 10_000 });
  await expect(fullLogSlot(page)).toBeVisible({ timeout: 10_000 });
}

async function openDrawerTab(page: Page, tabId: string, label: string) {
  const panel = drawer(page);
  const direct = panel.locator(`#kubernetes-drawer-tab-${tabId}`);
  if (await direct.isVisible().catch(() => false)) {
    await direct.click();
    return;
  }
  await expect(panel.locator("details.resource-more-tabs > summary")).toBeVisible();
  await panel.locator("details.resource-more-tabs > summary").click();
  await panel.getByRole("menuitem", { name: label, exact: true }).click();
}

async function closeDrawer(page: Page) {
  const panel = drawer(page);
  if (await panel.count()) {
    await panel.getByRole("button", { name: "Close panel", exact: true }).click().catch(() => {});
    await expect(panel).toHaveCount(0, { timeout: 5_000 }).catch(() => {});
  }
}

async function openWorkloadLogs(page: Page, name: string) {
  await selectView(page, "Workloads");
  const search = page.getByRole("textbox", { name: "Resource name", exact: true });
  await search.fill(name);
  const row = page.locator('[role="listitem"]').filter({ hasText: name }).first();
  await expect(row).toBeVisible({ timeout: 30_000 });
  await row.getByRole("button", { name: `Logs for ${name}`, exact: true }).click();
  await expect(drawer(page)).toBeVisible({ timeout: 10_000 });
  await expect(fullLogSlot(page)).toBeVisible({ timeout: 10_000 });
}

function logStatus(page: Page) {
  return fullLogSlot(page).locator(".log-status");
}

async function statusText(page: Page) {
  return (await logStatus(page).innerText()).trim();
}

async function waitStatus(page: Page, value: string, timeout = 20_000) {
  await expect(logStatus(page)).toHaveText(new RegExp(`^${value}$`), { timeout });
}

function sseRequests(page: Page) {
  const seen: Array<{ url: string; at: number }> = [];
  page.on("request", (request) => {
    if (/\/logs\/stream\?/.test(request.url())) seen.push({ url: request.url(), at: Date.now() });
  });
  return seen;
}

type Box = {
  left: number; right: number; top: number; bottom: number;
  width: number; height: number; clientWidth: number; scrollWidth: number;
  display: string; flexWrap: string; whiteSpace: string;
} | null;

/**
 * The compact-logs measurement taken before the fix: the header box and the
 * body box, the top row that is actually visible inside the body, and whether
 * the body can escape the panel. The first DOM row is not used because a live
 * read scrolls to the bottom, which legitimately parks earlier rows above the
 * scroll box's viewport.
 */
async function compactGeometry(page: Page) {
  return compactLogSlot(page).locator(".resource-log-viewer").evaluate((viewer) => {
    const box = (element: Element | null) => {
      if (!element) return null;
      const rect = element.getBoundingClientRect();
      return {
        left: rect.left, right: rect.right, top: rect.top, bottom: rect.bottom,
        width: rect.width, height: rect.height,
        clientWidth: (element as HTMLElement).clientWidth, scrollWidth: (element as HTMLElement).scrollWidth,
        display: getComputedStyle(element).display,
        flexWrap: getComputedStyle(element).flexWrap,
        whiteSpace: getComputedStyle(element).whiteSpace,
      };
    };
    const body = viewer.querySelector<HTMLElement>(".log-output");
    const header = viewer.querySelector<HTMLElement>(".log-heading");
    const footer = viewer.querySelector<HTMLElement>(".log-footer");
    const bodyRect = body?.getBoundingClientRect();
    const rows = [...viewer.querySelectorAll<HTMLElement>("[data-log-key]")].map((row) => {
      const rect = row.getBoundingClientRect();
      return { top: rect.top, bottom: rect.bottom, key: row.dataset.logKey ?? "" };
    });
    const visible = bodyRect ? rows.filter((row) => row.bottom > bodyRect.top + 0.5 && row.top < bodyRect.bottom - 0.5) : [];
    return {
      viewer: box(viewer),
      slot: box(viewer.closest(".resource-log-slot")),
      header: box(header),
      body: box(body),
      footer: box(footer),
      topVisible: visible.sort((left, right) => left.top - right.top)[0] ?? null,
      rowCount: rows.length,
      bodyScroll: body ? { clientWidth: body.clientWidth, scrollWidth: body.scrollWidth, clientHeight: body.clientHeight, scrollHeight: body.scrollHeight } : null,
      viewerScroll: { clientWidth: viewer.clientWidth, scrollWidth: viewer.scrollWidth },
      docOverflow: document.documentElement.scrollWidth - window.innerWidth,
    };
  });
}

/** The body and the footer must not paint past the compact card. */
async function assertContainment(page: Page, viewport: Viewport, theme: Theme, label: string) {
  const g = await compactGeometry(page);
  const bodyBottom = g.body?.bottom ?? Number.NaN;
  const footerBottom = g.footer?.bottom ?? Number.NaN;
  const cardBottom = g.viewer?.bottom ?? Number.NaN;
  const slotBottom = g.slot?.bottom ?? Number.NaN;
  soft("compact-fit", viewport.width, theme, `${label}: body bottom is at or above the card bottom`,
    Number.isFinite(bodyBottom) && bodyBottom <= cardBottom + 0.5,
    { bodyBottom, cardBottom, overflow: bodyBottom - cardBottom });
  soft("compact-fit", viewport.width, theme, `${label}: footer bottom is at or above the card bottom`,
    Number.isFinite(footerBottom) && footerBottom <= cardBottom + 0.5,
    { footerBottom, cardBottom, overflow: footerBottom - cardBottom });
  soft("compact-fit", viewport.width, theme, `${label}: the card itself stays inside its slot`,
    Number.isFinite(cardBottom) && Number.isFinite(slotBottom) && cardBottom <= slotBottom + 0.5,
    { cardBottom, slotBottom });
  record("compact-fit", viewport.width, theme, `${label}: geometry`, true, { bodyBottom, footerBottom, cardBottom, slotBottom });
}

async function assertCompact(page: Page, viewport: Viewport, theme: Theme, label: string) {
  const compact = compactLogSlot(page).locator('.resource-log-viewer[data-compact="true"]');
  await expect(compact).toBeVisible({ timeout: 20_000 });
  await expect(compact.getByText("Live logs", { exact: true })).toBeVisible();
  await expect.poll(async () => compact.locator("[data-log-key]").count(), { timeout: 20_000 }).toBeGreaterThan(10);
  await expect.poll(() => compact.locator(".log-output").evaluate((element) => element.scrollHeight > element.clientHeight), { timeout: 10_000 }).toBe(true);
  // A live read follows the bottom, so the topmost row is legitimately clipped
  // by the scroll box. The contract is about the first line of the read: park
  // the body at its start and measure there.
  await compact.locator(".log-output").evaluate((element) => {
    element.scrollTop = 0;
    element.dispatchEvent(new Event("scroll", { bubbles: true }));
  });
  await page.waitForTimeout(300);
  const g = await compactGeometry(page);
  const headerBottom = g.header?.bottom ?? Number.NaN;
  const bodyTop = g.body?.top ?? Number.NaN;
  const bodyBottom = g.body?.bottom ?? Number.NaN;
  soft("compact-logs", viewport.width, theme, `${label}: header and body do not overlap`, headerBottom <= bodyTop + 0.5, { headerBottom, bodyTop });
  soft("compact-logs", viewport.width, theme, `${label}: first visible line is below the header and fully inside the body`,
    Boolean(g.topVisible) && g.topVisible!.top >= headerBottom - 0.5 && g.topVisible!.top >= bodyTop - 0.5 && g.topVisible!.bottom <= bodyBottom + 0.5,
    { headerBottom, bodyTop, bodyBottom, topVisible: g.topVisible });
  soft("compact-logs", viewport.width, theme, `${label}: body scrolls inside its own box`, Boolean(g.bodyScroll) && g.bodyScroll!.scrollHeight > g.bodyScroll!.clientHeight, g.bodyScroll);
  soft("compact-logs", viewport.width, theme, `${label}: body has no horizontal overflow`, Boolean(g.bodyScroll) && g.bodyScroll!.scrollWidth <= g.bodyScroll!.clientWidth + 1, g.bodyScroll);
  soft("compact-logs", viewport.width, theme, `${label}: panel has no horizontal overflow`, Boolean(g.viewer) && g.viewer!.scrollWidth <= g.viewer!.clientWidth + 1 && g.docOverflow <= 1, { viewerScroll: g.viewerScroll, docOverflow: g.docOverflow });
  record("compact-logs", viewport.width, theme, `${label}: geometry`, true, g);
  await assertContainment(page, viewport, theme, label);
}

// ---------------------------------------------------------------------------
// The Logs tab header, one control row, and the read it drives.
// ---------------------------------------------------------------------------

type ToolbarState = {
  viewer: Box;
  primary: Box;
  secondary: Box;
  primaryChildren: Array<{ cls: string; box: Box }>;
  status: Box;
  container: Box;
  instance: Box;
  current: Box;
  previous: Box;
  since: Box;
  sinceSelect: Box;
  load: Box;
  levels: Box;
  levelFirst: Box;
  filter: Box;
  filterWrap: Box;
  panelLeft: number;
  chips: number;
  follow: number;
  followButtons: number;
  containerOptions: Array<{ value: string; text: string }>;
  docOverflow: number;
};

async function toolbarState(page: Page): Promise<ToolbarState> {
  return fullLogSlot(page).locator(".resource-log-viewer").evaluate((viewer) => {
    const box = (element: Element | null): Box => {
      if (!element) return null;
      const rect = element.getBoundingClientRect();
      const style = getComputedStyle(element);
      return {
        left: rect.left, right: rect.right, top: rect.top, bottom: rect.bottom,
        width: rect.width, height: rect.height,
        clientWidth: (element as HTMLElement).clientWidth, scrollWidth: (element as HTMLElement).scrollWidth,
        display: style.display, flexWrap: style.flexWrap, whiteSpace: style.whiteSpace,
      };
    };
    const query = (selector: string) => box(viewer.querySelector(selector));
    const primary = viewer.querySelector<HTMLElement>(".log-primary");
    const secondary = viewer.querySelector<HTMLElement>(".log-secondary");
    const toolbar = viewer.querySelector<HTMLElement>(".log-toolbar");
    const select = viewer.querySelector<HTMLSelectElement>('select[aria-label="Log container"]');
    const buttons = [...viewer.querySelectorAll("button")];
    // The rule is about the panel's own content edge, not another field. The
    // toolbar carries no padding or offset, so its content box is that edge.
    const viewerRect = viewer.getBoundingClientRect();
    const viewerStyle = getComputedStyle(viewer);
    const contentLeft = toolbar
      ? toolbar.getBoundingClientRect().left + parseFloat(getComputedStyle(toolbar).paddingLeft || "0")
      : viewerRect.left + parseFloat(viewerStyle.borderLeftWidth || "0") + parseFloat(viewerStyle.paddingLeft || "0");
    return {
      viewer: box(viewer),
      primary: box(primary),
      secondary: box(secondary),
      primaryChildren: primary ? [...primary.children].map((child) => ({ cls: child.className, box: box(child) })) : [],
      status: query(".log-status"),
      container: box(select),
      instance: query(".log-instance"),
      current: box([...viewer.querySelectorAll<HTMLButtonElement>(".log-instance button")].find((button) => button.textContent?.trim() === "Current") ?? null),
      previous: box([...viewer.querySelectorAll<HTMLButtonElement>(".log-instance button")].find((button) => button.textContent?.trim() === "Previous") ?? null),
      since: query(".log-since"),
      sinceSelect: query('select[aria-label="Since window"]'),
      load: query(".log-load-earlier"),
      levels: query(".log-levels"),
      levelFirst: box(viewer.querySelector(".log-levels button")),
      filter: query(".log-filter"),
      filterWrap: query(".log-filter-wrap"),
      panelLeft: Math.round(contentLeft * 100) / 100,
      chips: viewer.querySelectorAll(".log-container-chips").length,
      follow: viewer.querySelectorAll(".log-follow").length,
      followButtons: buttons.filter((button) => /^follow$/i.test((button.textContent ?? "").trim())).length,
      containerOptions: select ? [...select.options].map((option) => ({ value: option.value, text: option.text.trim() })) : [],
      docOverflow: document.documentElement.scrollWidth - window.innerWidth,
    };
  });
}

function oneLine(children: Array<{ box: Box }>) {
  const boxes = children.map((child) => child.box).filter((box): box is NonNullable<Box> => Boolean(box));
  if (boxes.length === 0) return false;
  const maxTop = Math.max(...boxes.map((box) => box.top));
  const minBottom = Math.min(...boxes.map((box) => box.bottom));
  return maxTop < minBottom;
}

const left = (box: Box) => (box ? Math.round(box.left * 100) / 100 : null);
const delta = (value: number | null, base: number) => (value === null ? null : Math.round((value - base) * 100) / 100);

// ---------------------------------------------------------------------------
// The drawer overlays; the list geometry must be identical.
// ---------------------------------------------------------------------------

async function listGeometry(page: Page, cardName: string) {
  return page.locator(`section[aria-label="${cardName}"]`).evaluate((card) => {
    const rect = (element: Element | null) => {
      if (!element) return null;
      const r = element.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
    };
    const tabRow = card.querySelector<HTMLElement>('[role="tablist"]');
    const aside = document.querySelector<HTMLElement>('[role="dialog"] aside');
    const backdrop = document.querySelector<HTMLButtonElement>('[role="dialog"] button[aria-label="Dismiss details"]');
    const asideStyle = aside ? getComputedStyle(aside) : null;
    const backdropStyle = backdrop ? getComputedStyle(backdrop) : null;
    const pane = document.querySelector<HTMLElement>(".kubernetes-explorer-content");
    const paneStyle = pane ? getComputedStyle(pane) : null;
    return {
      card: rect(card),
      cardScroll: { clientWidth: (card as HTMLElement).clientWidth, scrollWidth: (card as HTMLElement).scrollWidth },
      tabRow: tabRow ? { ...rect(tabRow)!, clientWidth: tabRow.clientWidth, scrollWidth: tabRow.scrollWidth } : null,
      rows: [...card.querySelectorAll<HTMLElement>('[role="listitem"]')].slice(0, 6).map((row) => ({
        width: Math.round(row.getBoundingClientRect().width),
        cells: [...row.querySelectorAll<HTMLElement>(".kubernetes-list-row > *")].map((cell) => ({
          text: (cell.textContent ?? "").trim().slice(0, 30),
          display: getComputedStyle(cell).display,
          width: Math.round(cell.getBoundingClientRect().width * 100) / 100,
        })),
      })),
      pane: pane ? { width: pane.getBoundingClientRect().width, paddingRight: paneStyle?.paddingRight ?? null, scrollWidth: pane.scrollWidth, clientWidth: pane.clientWidth } : null,
      docOverflow: document.documentElement.scrollWidth - window.innerWidth,
      aside: aside ? {
        ...rect(aside)!,
        background: asideStyle?.backgroundColor ?? null,
        opacity: asideStyle?.opacity ?? null,
        shadow: asideStyle?.boxShadow ?? null,
      } : null,
      backdrop: backdrop ? { background: backdropStyle?.backgroundColor ?? null, inset: rect(backdrop) } : null,
    };
  });
}

function listShape(g: Awaited<ReturnType<typeof listGeometry>>) {
  return JSON.stringify({
    card: g.card ? { left: Math.round(g.card.left), width: Math.round(g.card.width) } : null,
    tabRow: g.tabRow ? { clientWidth: g.tabRow.clientWidth, scrollWidth: g.tabRow.scrollWidth } : null,
    cells: g.rows.map((row) => ({ width: row.width, cells: row.cells.map((cell) => ({ display: cell.display, width: cell.width })) })),
  });
}

// ---------------------------------------------------------------------------
// The sync report fixture. The stack's real report supplies the durable
// first_ready_at and the kind rows; the forced state is a labelled fixture.
// ---------------------------------------------------------------------------

type SyncReport = Record<string, unknown> & {
  state?: string;
  age_s?: number;
  partial?: boolean;
  pending_kinds?: number;
  total_kinds?: number;
  ready_kinds?: number;
  failing_kinds?: number;
  kinds?: Record<string, { state?: string; partial?: boolean; error?: string; records?: number; observed_at?: string; skipped?: number }>;
  failing?: Array<{ kind: string; class?: string; since?: string; skipped?: number; records?: number }>;
  unreadable?: unknown[];
  first_ready_at?: string;
};

async function realSyncReport(request: APIRequestContext): Promise<SyncReport> {
  const baseURL = process.env.E2E_BASE_URL || "http://127.0.0.1:8080";
  const response = await request.get(`${baseURL}/api/admin/kubernetes/sync?cluster=${encodeURIComponent(cluster)}`, {
    headers: { "X-Gateway-Secret": process.env.E2E_GATEWAY_SECRET ?? "" },
    timeout: 30_000,
  });
  if (!response.ok()) throw new Error(`sync report HTTP ${response.status()}`);
  return response.json() as Promise<SyncReport>;
}

const minutesAgo = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();

function forcedReport(real: SyncReport, state: "syncing" | "partial" | "stale" | "error"): SyncReport {
  const published = real.first_ready_at ?? new Date(Date.now() - 3 * 60_000).toISOString();
  if (state === "syncing") {
    return {
      ...real,
      state: "syncing",
      age_s: 95,
      partial: false,
      pending_kinds: 3,
      ready_kinds: Math.max(1, (real.total_kinds ?? 6) - 3),
      failing_kinds: 0,
      kinds: {},
      failing: [],
      first_ready_at: published,
    };
  }
  if (state === "partial") {
    return {
      ...real,
      state: "partial",
      age_s: 130,
      partial: true,
      pending_kinds: 0,
      failing_kinds: 1,
      kinds: {
        Deployment: { state: "partial", partial: true, error: "record_rejected", records: 12, observed_at: minutesAgo(2) },
      },
      failing: [{ kind: "Deployment", class: "record_rejected", since: minutesAgo(2), skipped: 2, records: 12 }],
      first_ready_at: published,
    };
  }
  if (state === "stale") {
    return {
      ...real,
      state: "stale",
      age_s: 3600,
      partial: false,
      pending_kinds: 0,
      failing_kinds: 0,
      kinds: {},
      failing: [],
      first_ready_at: published,
    };
  }
  return {
    ...real,
    state: "error",
    age_s: 240,
    partial: true,
    pending_kinds: 0,
    failing_kinds: 1,
    kinds: {
      Node: { state: "error", error: "unavailable", records: 0, observed_at: minutesAgo(4) },
    },
    failing: [{ kind: "Node", class: "unavailable", since: minutesAgo(4), records: 0 }],
    first_ready_at: published,
  };
}

function syncRoute(page: Page, state: { report?: SyncReport }) {
  return page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/sync"), async (route) => {
    if (!state.report) { await route.continue(); return; }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(state.report) });
  });
}

// ===========================================================================
// Compact live logs on a Pod Overview and a Deployment Overview.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Compact live logs ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "multi-container-pod");
      await openDrawerTab(page, "overview", "Overview");
      await expect(compactLogSlot(page).locator('.resource-log-viewer[data-compact="true"]')).toBeVisible({ timeout: 20_000 });
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "pod");
      await assertCompact(page, viewport, theme, "Pod Overview");
      // The founder's break was at the panel's bottom edge, so capture the card
      // with the drawer scrolled to it as well as the initial paint.
      await drawer(page).locator(".resource-tabpanel").evaluate((panel) => { panel.scrollTop = panel.scrollHeight; });
      await page.waitForTimeout(300);
      await assertContainment(page, viewport, theme, "Pod Overview scrolled to the card bottom");
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "pod-bottom");
      await closeDrawer(page);

      await openWorkloadLogs(page, bulkDeployment);
      await openDrawerTab(page, "overview", "Overview");
      await expect(compactLogSlot(page).locator('.resource-log-viewer[data-compact="true"]')).toBeVisible({ timeout: 20_000 });
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "deployment");
      await assertCompact(page, viewport, theme, "Deployment Overview");
      await drawer(page).locator(".resource-tabpanel").evaluate((panel) => { panel.scrollTop = panel.scrollHeight; });
      await page.waitForTimeout(300);
      await assertContainment(page, viewport, theme, "Deployment Overview scrolled to the card bottom");
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "deployment-bottom");
    });
  }
}

// ===========================================================================
// Row 1 is one line, the container is a select, Current|Previous is one
// segmented control, Follow and the chip row are gone, Since+Load prepends.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Logs header ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      const streams = sseRequests(page);
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "multi-container-pod");
      const logs = podLogs(page);
      await waitStatus(page, "Live");
      // PeekPanel slides in over 200ms; measure the settled toolbar.
      await page.waitForTimeout(500);

      const g = await toolbarState(page);
      // No control is graded against another field. The
      // panel's content edge, row 1's first control and row 2's first control
      // share one x. Per-control offsets are recorded as evidence only.
      const panelLeft = g.panelLeft;
      const filterLeft = left(g.filter);
      const statusLeft = left(g.status);
      const levelLeft = left(g.levelFirst);
      const row1Delta = delta(statusLeft, panelLeft);
      const row2Delta = delta(levelLeft, panelLeft);
      const rowsDelta = delta(levelLeft, statusLeft ?? 0);
      const primaryDelta = delta(left(g.primary), panelLeft);
      const secondaryDelta = delta(left(g.secondary), panelLeft);
      const units = { status: g.status, container: g.container, instance: g.instance, since: g.since };
      const deltas = Object.fromEntries(Object.entries(units).map(([name, box]) => [name, delta(left(box), panelLeft)]));
      const segmentDeltas = { current: delta(left(g.current), panelLeft), previous: delta(left(g.previous), panelLeft) };
      const loadDelta = delta(left(g.load), panelLeft);

      soft("logs-header", viewport.width, theme, "row 1 is one visual line at 1440/1024", viewport.width === 390 ? true : oneLine(g.primaryChildren), { primary: g.primary, children: g.primaryChildren });
      soft("logs-header", viewport.width, theme, "row 2 is one visual line at 1440/1024", viewport.width === 390 ? true : Boolean(g.levels && g.filter && g.levels.top < g.filter.bottom && g.filter.top < g.levels.bottom), { levels: g.levels, filter: g.filter });
      const order = g.primaryChildren
        .map((child) => ["log-status", "log-container", "log-instance", "log-since"].find((name) => child.cls.split(/\s+/).includes(name)))
        .join(",");
      soft("logs-header", viewport.width, theme, "row 1 order is status, container, Current|Previous, Since+Load",
        order === "log-status,log-container,log-instance,log-since", { order, classes: g.primaryChildren.map((child) => child.cls) });
      soft("logs-header", viewport.width, theme, "container is a select with one option per container",
        g.containerOptions.length === 2 && g.containerOptions.some((option) => option.text === "app") && g.containerOptions.some((option) => option.text === "metrics-sidecar"),
        g.containerOptions);
      soft("logs-header", viewport.width, theme, "Current|Previous is exactly one segmented control with two segments",
        Boolean(g.instance) && (await logs.locator(".log-instance").count()) === 1 && (await logs.locator(".log-instance button").count()) === 2,
        { groups: await logs.locator(".log-instance").count(), buttons: await logs.locator(".log-instance button").count() });
      soft("logs-header", viewport.width, theme, "no Follow control and no chip row in the full panel",
        g.chips === 0 && g.follow === 0 && g.followButtons === 0
          && (await drawer(page).getByRole("button", { name: "Follow", exact: true }).count()) === 0,
        { chips: g.chips, follow: g.follow, followButtons: g.followButtons });

      record("logs-header", viewport.width, theme, "segments", true, segmentDeltas);
      record("logs-header", viewport.width, theme, "alignment", true, {
        panelLeft, filterLeft, statusLeft, levelLeft, row1Delta, row2Delta, rowsDelta, primaryDelta, secondaryDelta,
        deltas, segmentDeltas, loadDelta,
      });
      soft("header-alignment", viewport.width, theme, "row 1's first control (the Live pill) is flush to the panel content edge",
        row1Delta !== null && Math.abs(row1Delta) <= 1, { panelLeft, statusLeft, row1Delta });
      soft("header-alignment", viewport.width, theme, "row 2's first control (the first level pill) is flush to the panel content edge",
        row2Delta !== null && Math.abs(row2Delta) <= 1, { panelLeft, levelLeft, row2Delta });
      soft("header-alignment", viewport.width, theme, "both rows share one left edge (0px delta)",
        rowsDelta !== null && Math.abs(rowsDelta) <= 1, { statusLeft, levelLeft, rowsDelta });
      soft("header-alignment", viewport.width, theme, "neither row container is indented from the panel content edge",
        primaryDelta !== null && Math.abs(primaryDelta) <= 1 && secondaryDelta !== null && Math.abs(secondaryDelta) <= 1,
        { primaryDelta, secondaryDelta, panelLeft });
      await saveCapture(page, "kubernetes-live-logs-header", viewport.width, theme, "row1");

      // The container select drives the read.
      const containerSelect = logs.locator('select[aria-label="Log container"]');
      await containerSelect.selectOption("metrics-sidecar");
      await expect(logOutput(page)).toContainText("container=metrics-sidecar", { timeout: 20_000 });
      soft("logs-header", viewport.width, theme, "switching the container reissues the stream for it",
        streams.some((entry) => /container=metrics-sidecar/.test(entry.url)), streams.slice(-2).map((entry) => entry.url.slice(-120)));
      await saveCapture(page, "kubernetes-live-logs-header", viewport.width, theme, "container-switched");

      // Previous switches the instance and shows the previous container read.
      await logs.getByRole("button", { name: "Previous container logs", exact: true }).click();
      await waitStatus(page, "Previous");
      await expect(logOutput(page)).toContainText(/fakekube previous .*container=metrics-sidecar/, { timeout: 20_000 });
      soft("logs-header", viewport.width, theme, "Previous asks the server for the previous instance",
        streams.some((entry) => /previous=true/.test(entry.url) && /container=metrics-sidecar/.test(entry.url)), streams.slice(-2).map((entry) => entry.url.slice(-140)));
      await saveCapture(page, "kubernetes-live-logs-header", viewport.width, theme, "previous");
      await logs.getByRole("button", { name: "Current", exact: true }).click();
      await waitStatus(page, "Live");
      await expect(logOutput(page)).not.toContainText("fakekube previous", { timeout: 20_000 });
      await closeDrawer(page);

      // Workload read: no chip row, a pod selector is allowed, and Since+Load
      // prepends one bounded history read without restarting the live read.
      const earlierRequests: string[] = [];
      page.on("request", (request) => {
        if (/\/workloads\/[^/]+\/[^/]+\/logs\?/.test(request.url())) earlierRequests.push(request.url());
      });
      await openWorkloadLogs(page, bulkDeployment);
      const workload = workloadLogs(page);
      await waitStatus(page, "Live");
      await page.waitForTimeout(500);
      const wg = await toolbarState(page);
      soft("logs-header", viewport.width, theme, "workload row 1 is one visual line at 1440/1024", viewport.width === 390 ? true : oneLine(wg.primaryChildren), wg.primaryChildren);
      soft("workload-containers", viewport.width, theme, "workload container select lists All containers first",
        wg.containerOptions[0]?.text === "All containers" && wg.containerOptions[0]?.value === "*", wg.containerOptions);
      soft("logs-header", viewport.width, theme, "workload read has no chip row or Follow", wg.chips === 0 && wg.follow === 0 && wg.followButtons === 0, { chips: wg.chips, follow: wg.follow });
      await saveCapture(page, "kubernetes-live-logs-header", viewport.width, theme, "workload-row1");

      const output = logOutput(page);
      await expect(output.locator("[data-log-key]").first()).toBeVisible({ timeout: 20_000 });
      await expect.poll(async () => output.locator("[data-log-key]").count(), { timeout: 20_000 }).toBeGreaterThan(50);
      const before = await output.locator("[data-log-key]").count();
      const streamCountBefore = streams.length;
      const load = workload.getByRole("button", { name: "Load logs since that window", exact: true });
      await load.click();
      await expect(load).not.toHaveText("Loading", { timeout: 20_000 });
      await expect.poll(async () => output.locator("[data-log-key]").count(), { timeout: 25_000 }).toBeGreaterThan(before + 50);
      const after = await output.locator("[data-log-key]").count();
      const requestURL = earlierRequests.at(-1) ?? "";
      const tail = Number(new URL(requestURL, "http://x").searchParams.get("tail_lines") ?? "0");
      await page.waitForTimeout(1_500);
      soft("logs-header", viewport.width, theme, "Since+Load prepends lines", after > before + 50, { before, after });
      soft("logs-header", viewport.width, theme, "Since+Load is one bounded read", tail > 0 && tail <= 1000, { tail, requestURL: requestURL.replace(/^https?:\/\/[^/]+/, "").slice(0, 260) });
      soft("logs-header", viewport.width, theme, "Since+Load does not restart the live read", streams.length === streamCountBefore, { before: streamCountBefore, after: streams.length });
      await saveCapture(page, "kubernetes-live-logs-header", viewport.width, theme, "load");
    });
  }
}

// ===========================================================================
// Opening the drawer overlays; the list is untouched and opaque-covered.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Drawer overlay ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "resources");
      await selectView(page, "Workloads");
      const workloads = page.getByRole("region", { name: "Workloads", exact: true });
      await expect.poll(async () => workloads.locator('[role="listitem"]').count(), { timeout: 45_000 }).toBeGreaterThan(5);
      await page.waitForTimeout(500);

      const closed = await listGeometry(page, "Workloads");
      await saveCapture(page, "kubernetes-live-drawer", viewport.width, theme, "workloads-closed");
      const logButton = page.getByRole("button", { name: `Logs for ${bulkDeployment}`, exact: true });
      await expect(logButton).toBeVisible({ timeout: 30_000 });
      await logButton.click();
      await expect(drawer(page)).toBeVisible({ timeout: 10_000 });
      await page.waitForTimeout(600);
      const open = await listGeometry(page, "Workloads");
      await saveCapture(page, "kubernetes-live-drawer", viewport.width, theme, "workloads-open");

      soft("drawer-overlay", viewport.width, theme, "Workloads list geometry is identical while the drawer is open",
        listShape(closed) === listShape(open), { closed: listShape(closed), open: listShape(open) });
      soft("drawer-overlay", viewport.width, theme, "Workloads tab row has no horizontal scrollbar",
        Boolean(open.tabRow) && open.tabRow!.scrollWidth <= open.tabRow!.clientWidth + 1 && Boolean(closed.tabRow) && closed.tabRow!.scrollWidth <= closed.tabRow!.clientWidth + 1,
        { open: open.tabRow, closed: closed.tabRow });
      soft("drawer-overlay", viewport.width, theme, "no Workloads column folds under the drawer",
        open.rows.length > 0 && open.rows.every((row) => row.cells.filter((cell) => cell.display !== "none" && cell.text !== "").length >= 3),
        open.rows.map((row) => row.cells));
      soft("drawer-overlay", viewport.width, theme, "drawer surface is opaque with a shadow",
        Boolean(open.aside) && open.aside!.opacity === "1" && /^rgb\(/.test(open.aside!.background ?? "") && (open.aside!.shadow ?? "none") !== "none",
        open.aside);
      soft("drawer-overlay", viewport.width, theme, "a dimming backdrop covers the list",
        Boolean(open.backdrop) && /rgba\([^)]*,\s*0?\.[0-9]+\)/.test(open.backdrop!.background ?? ""),
        open.backdrop);
      soft("drawer-overlay", viewport.width, theme, "drawer opening adds no horizontal overflow",
        open.docOverflow <= 1 && Boolean(open.cardScroll) && open.cardScroll!.scrollWidth <= open.cardScroll!.clientWidth + 1,
        { docOverflow: open.docOverflow, cardScroll: open.cardScroll });

      await closeDrawer(page);
      await page.waitForTimeout(500);
      const reclosed = await listGeometry(page, "Workloads");
      soft("drawer-overlay", viewport.width, theme, "closing restores the identical Workloads layout",
        listShape(reclosed) === listShape(closed), { closed: listShape(closed), reclosed: listShape(reclosed) });
      await saveCapture(page, "kubernetes-live-drawer", viewport.width, theme, "workloads-closed-again");

      // Node Pods, same contract.
      await selectView(page, "Nodes");
      const allNodes = page.getByRole("button", { name: "All nodes", exact: true });
      if (await allNodes.isVisible().catch(() => false)) await allNodes.click();
      const nodeButton = page.getByRole("button", { name: "View pods on node-a", exact: true });
      await expect(nodeButton).toBeVisible({ timeout: 30_000 });
      await nodeButton.click();
      const nodes = page.getByRole("region", { name: "Nodes", exact: true });
      await expect.poll(async () => nodes.locator('[role="listitem"]').count(), { timeout: 30_000 }).toBeGreaterThan(2);
      await page.waitForTimeout(400);
      const nodeClosed = await listGeometry(page, "Nodes");
      await saveCapture(page, "kubernetes-live-drawer", viewport.width, theme, "nodes-closed");
      await nodes.locator('[role="listitem"]').filter({ hasText: "multi-container-pod" }).first()
        .getByRole("button", { name: "Logs for multi-container-pod", exact: true }).click();
      await expect(drawer(page)).toBeVisible({ timeout: 10_000 });
      await page.waitForTimeout(600);
      const nodeOpen = await listGeometry(page, "Nodes");
      await saveCapture(page, "kubernetes-live-drawer", viewport.width, theme, "nodes-open");
      soft("drawer-overlay", viewport.width, theme, "Node Pods geometry is identical while the drawer is open",
        listShape(nodeClosed) === listShape(nodeOpen), { closed: listShape(nodeClosed), open: listShape(nodeOpen) });
      soft("drawer-overlay", viewport.width, theme, "Node Pods tab row has no horizontal scrollbar",
        !nodeOpen.tabRow || nodeOpen.tabRow!.scrollWidth <= nodeOpen.tabRow!.clientWidth + 1,
        nodeOpen.tabRow);
      soft("drawer-overlay", viewport.width, theme, "drawer surface stays opaque over Node Pods",
        Boolean(nodeOpen.aside) && nodeOpen.aside!.opacity === "1" && /^rgb\(/.test(nodeOpen.aside!.background ?? ""),
        nodeOpen.aside);
      await closeDrawer(page);
      await page.waitForTimeout(400);
      const nodeReclosed = await listGeometry(page, "Nodes");
      soft("drawer-overlay", viewport.width, theme, "closing restores the identical Node Pods layout",
        listShape(nodeReclosed) === listShape(nodeClosed), { closed: listShape(nodeClosed), reclosed: listShape(nodeReclosed) });
    });
  }
}

// ===========================================================================
// Preparing belongs to first publication; routine refresh uses the top bar.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Sync states ${viewport.width} ${theme}`, async ({ browser, request }) => {
      const real = await realSyncReport(request);
      expect(real.first_ready_at, "the stack must have published before the strip proof").toBeTruthy();
      const forced: { report?: SyncReport } = {};
      const page = await newPage(browser, viewport, theme);
      await syncRoute(page, forced);

      // Never published: Preparing with progress, unchanged.
      forced.report = {
        ...forcedReport(real, "syncing"),
        state: "syncing",
        age_s: 0,
        pending_kinds: 4,
        total_kinds: 12,
        ready_kinds: 8,
        first_ready_at: "0001-01-01T00:00:00Z",
      };
      // A snapshot taken before the route exists: fulfilling from a live
      // route.fetch() races the page's own refetch and can dispose the body.
      const baseURL = process.env.E2E_BASE_URL || "http://127.0.0.1:8080";
      const overviewResponse = await request.get(`${baseURL}/api/admin/kubernetes/overview?cluster=${encodeURIComponent(cluster)}`, {
        headers: { "X-Gateway-Secret": process.env.E2E_GATEWAY_SECRET ?? "" },
        timeout: 30_000,
      });
      expect(overviewResponse.ok(), `overview snapshot HTTP ${overviewResponse.status()}`).toBe(true);
      const overviewSnapshot = await overviewResponse.json();
      const preparingOverview = {
        ...overviewSnapshot,
        sync: {
          state: "syncing",
          age_s: 0,
          partial: false,
          progress: {
            step: "listing",
            step_index: 2,
            step_total: 4,
            steps_done: ["connected"],
            counts: { Pod: 12, Deployment: 4 },
            kinds_done: 12,
            kinds_total: 20,
            cluster_version: "v1.31.0",
            node_count: 2,
            started_at: minutesAgo(1),
            updated_at: new Date().toISOString(),
          },
        },
      };
      let detailedProgress = true;
      await page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/overview"), (route) =>
        route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ ...preparingOverview, sync: { ...preparingOverview.sync, progress: detailedProgress ? preparingOverview.sync.progress : undefined } }) }));
      await openKubernetes(page, "overview");
      await expect(page.locator("[data-preparing-panel]")).toBeVisible({ timeout: 60_000 });
      soft("sync-states", viewport.width, theme, "never-published cluster shows Preparing", (await page.locator("body").innerText()).includes("Preparing") || (await page.locator("[data-preparing-panel]").isVisible()), "preparing");
      soft("sync-states", viewport.width, theme, "Preparing shows progress", await page.getByRole("progressbar", { name: "Read 12 of 20 resource types", exact: true }).isVisible(), "progressbar");
      soft("sync-states", viewport.width, theme, "never-published cluster has no data view", (await page.getByRole("region", { name: "Workloads", exact: true }).count()) === 0, "workloads card");
      await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, "preparing");
      await closeDrawer(page);

      await expect(page.locator("[data-preparing-panel] [data-step]")).toHaveCount(4);
      await expect(page.locator("[data-preparing-panel] [role=progressbar]")).toHaveCount(1);
      const listingBar = page.getByRole("progressbar", { name: "Read 12 of 20 resource types", exact: true });
      await expect(listingBar).toHaveAttribute("aria-valuenow", "12");
      await expect(listingBar).toHaveAttribute("aria-valuemax", "20");
      await expect(page.locator("[data-preparing-panel]")).not.toContainText(/\d+\s*%|ETA|usually under|estimated/i);
      const positions = await page.locator("[data-preparing-panel]").evaluate((panel) => ({
        rowsBottom: Math.max(...Array.from(panel.querySelectorAll("[data-step]")).map((row) => row.getBoundingClientRect().bottom)),
        barTop: panel.querySelector("[role=progressbar]")!.getBoundingClientRect().top,
        overflow: panel.scrollWidth > panel.clientWidth,
      }));
      expect(positions.barTop).toBeGreaterThanOrEqual(positions.rowsBottom);
      expect(positions.overflow).toBe(false);
      detailedProgress = false;
      await page.reload();
      await expect(page.locator("[data-preparing-panel] [data-state=unknown]")).toHaveCount(4);
      const unknownBar = page.getByRole("progressbar", { name: "Waiting for the first read to start", exact: true });
      await expect(unknownBar).toBeVisible();
      await expect(unknownBar).not.toHaveAttribute("aria-valuenow");
      await expect(page.locator("[data-preparing-panel] [data-state=done], [data-preparing-panel] [data-state=active]")).toHaveCount(0);
      await expect(page.locator("[data-preparing-panel]")).not.toContainText(/\d+\s*%|ETA|usually under|estimated/i);
      await page.emulateMedia({ reducedMotion: "reduce" });
      expect(await page.locator("[data-preparing-panel] [data-preparing-motion]").evaluateAll((nodes) => nodes.every((node) => getComputedStyle(node).display === "none" || getComputedStyle(node).animationName === "none"))).toBe(true);
      await expect(page.locator("[data-preparing-panel] [aria-live], [data-preparing-panel] [role=status]")).toHaveCount(0);
      await expect(page.locator("[data-preparing-panel] [role=progressbar]")).toHaveCount(1);
      await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, "unknown-progress");

      // Published failures are named in the top bar, with the details behind it; routine syncing stays quiet.
      const states = [
        { state: "syncing" as const },
        { state: "partial" as const, indicator: "degraded", headline: "Sync incomplete" },
        { state: "stale" as const, indicator: "degraded", headline: "Sync incomplete" },
        { state: "error" as const, indicator: "failed", headline: "Sync failed" },
      ];
      for (const item of states) {
        forced.report = forcedReport(real, item.state);
        await openKubernetes(page, "resources");
        await selectView(page, "Workloads");
        const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
        await expect.poll(async () => rows.count(), { timeout: 45_000 }).toBeGreaterThan(0);
        if (item.state === "syncing") {
          await expect(page.locator("[data-sync-state]")).toHaveText("Syncing");
          await expect(page.locator("[data-sync-strip], [data-preparing-panel]")).toHaveCount(0);
          await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, "silent-syncing");
          continue;
        }
        const status = page.locator(`[data-sync-state="${item.indicator}"]`);
        await expect(status).toBeVisible({ timeout: 20_000 });
        const statusText = (await status.innerText()).replace(/\s+/g, " ").trim();
        soft("sync-states", viewport.width, theme, `${item.state}: Preparing never renders`, (await page.locator("[data-sync-health]").count()) === 0 && !(await page.locator("body").innerText()).includes("Preparing the cluster"), statusText);
        soft("sync-states", viewport.width, theme, `${item.state}: the top bar names the state and how old the data is`, statusText.startsWith(`${item.headline} — showing `), statusText);
        await status.locator("[data-sync-details-trigger]").click();
        const details = page.getByRole("region", { name: "Sync status details", exact: true });
        await expect(details).toBeVisible();
        soft("sync-states", viewport.width, theme, `${item.state}: the details carry Retry`, (await details.getByRole("button", { name: "Retry sync", exact: true }).count()) === 1, "retry");
        soft("sync-states", viewport.width, theme, `${item.state}: the view keeps its data`, (await rows.count()) > 0, await rows.count());
        if (item.state === "partial" || item.state === "error") {
          soft("sync-states", viewport.width, theme, `${item.state}: the details name the failing kind`, (await details.locator("[data-sync-problem]").count()) >= 1, (await details.innerText()).slice(0, 240));
        }
        await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, item.state);
      }

      // Reload mid-resync: data and the existing indicator, never Preparing.
      forced.report = forcedReport(real, "syncing");
      await watchPreparationFlashes(page);
      await page.reload();
      await expect(page.getByRole("tablist", { name: "Kubernetes views", exact: true })).toBeVisible({ timeout: 60_000 });
      await selectView(page, "Workloads");
      await expect.poll(async () => page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]').count(), { timeout: 45_000 }).toBeGreaterThan(0);
      await expect(page.locator("[data-sync-state]")).toHaveText("Syncing", { timeout: 20_000 });
      await expect(page.locator("[data-sync-strip], [data-preparing-panel]")).toHaveCount(0);
      soft("sync-states", viewport.width, theme, "reload mid-resync shows data with no extra loading surface",
        (await page.locator("[data-sync-health]").count()) === 0 && !(await page.locator("body").innerText()).includes("Preparing the cluster"),
        "reload");
      expect(await page.evaluate(() => sessionStorage.getItem("unexpected-preparation"))).toBeNull();
      await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, "reload-mid-resync");

      // Retry still reaches the server.
      const retry = page.getByRole("button", { name: "Refresh Kubernetes data", exact: true });
      const syncCalls = { count: 0 };
      page.on("request", (request) => { if (request.url().includes("/api/admin/kubernetes/sync")) syncCalls.count++; });
      const before = syncCalls.count;
      await retry.focus();
      await expect(retry).toBeFocused();
      await page.keyboard.press("Enter");
      await expect.poll(() => syncCalls.count, { timeout: 15_000 }).toBeGreaterThan(before);
      soft("sync-states", viewport.width, theme, "Retry re-reads the sync report", syncCalls.count > before, { before, after: syncCalls.count });
    });
  }
}

// Observe transient gates as well as the settled screen across real reloads.
async function watchPreparationFlashes(page: Page) {
  await page.addInitScript(() => {
    const watch = () => {
      if (document.querySelector("[data-preparing-panel]")) sessionStorage.setItem("unexpected-preparation", "true");
    };
    new MutationObserver(watch).observe(document, { childList: true, subtree: true });
  });
}

for (const viewport of viewports.filter((entry) => entry.width !== 1024)) {
  for (const theme of themes) {
    test(`Published restart warming snapshot recovers ${viewport.width} ${theme}`, async ({ browser, request }) => {
      const before = await realSyncReport(request);
      expect(before.first_ready_at).toBeTruthy();
      const page = await newPage(browser, viewport, theme);
      await watchPreparationFlashes(page);
      await openKubernetes(page, "resources");
      const renewal = await page.request.post(`${controlURL}/renew-credential`, { timeout: 120_000 });
      expect(renewal.ok()).toBe(true);
      expect((await renewal.json()).first_ready_at).toBe(before.first_ready_at);
      const restart = await page.request.post(`${controlURL}/restart`, { timeout: 120_000 });
      expect(restart.ok()).toBe(true);
      expect((await restart.json()).first_ready_at).toBe(before.first_ready_at);

      // A controlled empty warming envelope over a real restarted process/store.
      // Only the empty-to-ready timing is a route fixture, not persistence.
      let warming = true;
      let emptyReads = 0;
      let restoredReads = 0;
      await page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/sync"), async (route) => {
        await page.waitForTimeout(350);
        await route.fulfill({ json: warming ? forcedReport(before, "syncing") : { ...before, state: "ready", pending_kinds: 0, failing_kinds: 0 } });
      });
      await page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/workloads"), async (route) => {
        if (warming) {
          emptyReads++;
          await route.fulfill({ json: { items: [], truncated: false, sync: { state: "syncing", age_s: 0, partial: false } } });
        } else {
          restoredReads++;
          await route.continue();
        }
      });
      await page.reload();
      await selectView(page, "Workloads");
      await expect(page.getByText("No workloads in this scope.", { exact: true })).toBeVisible();
      expect(emptyReads).toBeGreaterThan(0);
      await expect(page.locator("[data-sync-state]")).toHaveText("Syncing");
      await expect(page.locator("[data-preparing-panel], [data-sync-strip]")).toHaveCount(0);
      await saveCapture(page, "kubernetes-live-warming", viewport.width, theme, "empty-after-restart");
      // Do not forge readiness before the restarted worker actually publishes.
      await expect.poll(async () => (await realSyncReport(request)).state, { timeout: 60_000 }).toBe("ready");
      warming = false;
      // No Refresh click or navigation: report readiness must invalidate the
      // scoped empty snapshot itself, while the selection stays Workloads.
      await expect.poll(() => restoredReads, { timeout: 45_000 }).toBeGreaterThan(0);
      const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
      await expect.poll(() => rows.count(), { timeout: 45_000 }).toBeGreaterThan(0);
      await expect(viewTab(page, "Workloads")).toHaveAttribute("aria-selected", "true");
      await expect(page.locator("[data-preparing-panel], [data-sync-strip]")).toHaveCount(0);
      expect(await page.evaluate(() => sessionStorage.getItem("unexpected-preparation"))).toBeNull();
      expect((await realSyncReport(request)).first_ready_at).toBe(before.first_ready_at);
      await saveCapture(page, "kubernetes-live-warming", viewport.width, theme, "recovered-without-refresh");
    });

    test(`Independent cluster publication classifications ${viewport.width} ${theme}`, async ({ browser, request }) => {
      const real = await realSyncReport(request);
      expect(real.first_ready_at).toBeTruthy();
      const page = await newPage(browser, viewport, theme);
      const fresh = "new-cluster";
      const summary = (id: string) => ({ id, display_name: id, provider: "Kubernetes", version: "v1.31", health: "syncing", nodes: 2, ready_nodes: 2, pods: 12, running_pods: 12, warnings: 0, observed_at: new Date().toISOString(), sync: { state: "syncing", age_s: 0, partial: false } });
      await page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/clusters"), (route) => route.fulfill({ json: { multiple: true, clusters: [summary(cluster), summary(fresh)] } }));
      await page.route((url) => url.pathname.endsWith("/api/admin/kubernetes/sync"), (route) => route.fulfill({ json: { ...forcedReport(real, "syncing"), first_ready_at: new URL(route.request().url()).searchParams.get("cluster") === fresh ? undefined : real.first_ready_at } }));
      await openApp(page, "/agent/kubernetes");
      const publishedRow = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
      const freshRow = page.getByRole("article", { name: `Cluster ${fresh}`, exact: true });
      await expect(publishedRow.locator("[data-sync-state-label]")).toHaveText("Syncing");
      await expect(publishedRow.locator("[data-first-sync]")).toHaveCount(0);
      await expect(freshRow.locator("[data-sync-state-label]")).toHaveText("Preparing");
      await expect(freshRow.locator("[data-first-sync]")).toHaveCount(1);
      await verifyThemeAndQuietPage(page, theme);
      await page.screenshot({ path: capturePath("kubernetes-live-isolation", viewport.width, theme, "fleet"), animations: "disabled" });
      await openKubernetes(page, "resources");
      await selectView(page, "Workloads");
      await expect.poll(() => page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]').count(), { timeout: 45_000 }).toBeGreaterThan(0);
      await expect(page.locator("[data-sync-state]")).toHaveText("Syncing");
      await expect(page.locator("[data-preparing-panel], [data-sync-strip]")).toHaveCount(0);
      await saveCapture(page, "kubernetes-live-isolation", viewport.width, theme, "published-usable");
      // This fixture proves independent presentation, not authorization for a
      // server-unknown cluster. The real server must still refuse that cluster.
      await openApp(page, "/agent/kubernetes");
      await expect(publishedRow.locator("[data-sync-state-label]")).toHaveText("Syncing");
      await expect(freshRow.locator("[data-sync-state-label]")).toHaveText("Preparing");
      await expect(publishedRow.locator("[data-first-sync]")).toHaveCount(0);
      await expect(freshRow.locator("[data-first-sync]")).toHaveCount(1);
    });
  }
}

// ===========================================================================
// Sync states durability: first_ready_at survives a versus restart.
// ===========================================================================
for (const viewport of viewports.filter((entry) => entry.width !== 1024)) for (const theme of themes) {
test(`first_ready_at survives a versus restart ${viewport.width} ${theme}`, async ({ browser, request }, testInfo) => {
  test.setTimeout(240_000);
  const page = await newPage(browser, viewport, theme);
  await openKubernetes(page, "resources");
  const before = await realSyncReport(request);
  expect(before.first_ready_at, "first_ready_at before restart").toBeTruthy();
  await watchPreparationFlashes(page);
  // Compare the explicit cluster wire query with the default scope used by the
  // seed, so a fixture scope mismatch cannot be misreported as lost inventory.
  const sample = async (stage: string) => {
    for (const scope of [`cluster=${encodeURIComponent(cluster)}&`, ""]) {
      const response = await page.request.get(`/api/admin/kubernetes/workloads?${scope}limit=20`);
      const body = await response.json();
      const restored = response.ok() && body.items?.length > 0 && Boolean(body.sync?.state);
      const unavailable = !response.ok() && response.status() >= 400
        && typeof body.code === "string" && body.code.length > 0;
      const truthful = stage === "before" || stage === "settled" || stage === "manual-refresh"
        ? restored : restored || unavailable;
      record("restart", viewport.width, theme, `${stage} ${scope ? "explicit" : "default"} scope`, truthful, {
        at: new Date().toISOString(), endpoint: `/api/admin/kubernetes/workloads?${scope}limit=20`,
        status: response.status(), code: body.code, retry_after: response.headers()["retry-after"] ?? null,
        ...(!response.ok() ? { error_body: body } : {}),
        items: body.items?.length, total: body.total, counts: body.counts, sync: body.sync,
      });
      expect.soft(truthful, `${stage}: authorized nonzero publication or explicit not-ready/failure, never successful empty`).toBe(true);
    }
    record("restart", viewport.width, theme, `${stage} sync report`, true, await realSyncReport(request));
  };
  const provenance = async (stage: string, proofs = false) => {
    if (process.env.E2E_LIVE_LOGS_PROVENANCE !== "1") return;
    const response = await page.request.get(`${controlURL}/restart-provenance${proofs ? "?proof=1" : ""}`);
    expect(response.ok(), "run-owned provenance capture must be observable").toBe(true);
    await testInfo.attach(`restart-provenance-${stage}`, { body: JSON.stringify(await response.json()), contentType: "application/json" });
  };
  await sample("before");
  if (!controlURL) throw new Error("E2E_LIVE_LOGS_CONTROL_URL is required for the restart proof");
  if (process.env.E2E_LIVE_LOGS_PROVENANCE === "1") {
    // Recreate the preceding successful epoch-changing case once, then admit
    // the same-token restart on rendered recovery rather than a global sleep.
    expect((await page.request.post(`${controlURL}/renew-credential`, { timeout: 120_000 })).ok()).toBe(true);
    expect((await page.request.post(`${controlURL}/restart`, { timeout: 120_000 })).ok()).toBe(true);
    await openKubernetes(page, "resources");
    await selectView(page, "Workloads");
    await expect.poll(() => page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]').count(), { timeout: 60_000 }).toBeGreaterThan(0);
    await sample("primed-same-credential");
  }
  const renewal = await page.request.post(`${controlURL}/renew-credential`, { timeout: 120_000 });
  expect(renewal.ok()).toBe(true);
  const renewed = await renewal.json() as { first_ready_at?: string };
  expect(renewed.first_ready_at).toBe(before.first_ready_at);
  const restart = await page.request.post(`${controlURL}/restart`, { timeout: 120_000 });
  expect(restart.ok(), `restart HTTP ${restart.status()}`).toBe(true);
  const after = await restart.json() as { restarted?: boolean; first_ready_at?: string | null };
  soft("sync-states", viewport.width, theme, "first_ready_at survives the versus restart", Boolean(after.restarted) && after.first_ready_at === before.first_ready_at, { before: before.first_ready_at, after });
  await provenance("before-response");
  await sample("after");
  await openKubernetes(page, "resources");
  await selectView(page, "Workloads");
  const workloadResponse = await page.request.get(`/api/admin/kubernetes/workloads?cluster=${encodeURIComponent(cluster)}&limit=20`);
  const workloadBody = await workloadResponse.json();
  const initialTruthful = workloadResponse.ok()
    ? workloadBody.items?.length > 0 && Boolean(workloadBody.sync?.state)
    : workloadResponse.status() === 503 && workloadBody.code === "inventory_not_ready" && workloadBody.retryable === true;
  record("restart", viewport.width, theme, "actual workload response", initialTruthful, { at: new Date().toISOString(), status: workloadResponse.status(), code: workloadBody.code, retryable: workloadBody.retryable, retry_after: workloadResponse.headers()["retry-after"] ?? null, ...(!workloadResponse.ok() ? { error_body: workloadBody } : {}), items: workloadBody.items?.length, total: workloadBody.total, counts: workloadBody.counts, sync: workloadBody.sync });
  await provenance("after-response-and-diagnostic-proofs", true);
  expect.soft(initialTruthful, "initial restart read must be authorized nonzero or typed retryable not-ready").toBe(true);
  await saveCapture(page, "published-restart", viewport.width, theme, "real-workloads");
  try {
    await expect.poll(async () => page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]').count(), { timeout: 60_000 }).toBeGreaterThan(0);
  } finally {
    await sample("settled");
    await saveCapture(page, "published-restart", viewport.width, theme, "settled-workloads");
    // Distinguish an endpoint still serving zeros from a cached initial empty
    // response after the producer commits a nonempty replacement.
    await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
    await page.waitForTimeout(1500);
    await sample("manual-refresh");
    record("restart", viewport.width, theme, "rows after explicit refresh", true,
      await page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]').count());
    await saveCapture(page, "published-restart", viewport.width, theme, "manual-refresh");
  }
  soft("sync-states", viewport.width, theme, "Preparing does not come back after the restart",
    (await page.locator("[data-sync-health]").count()) === 0 && !(await page.locator("body").innerText()).includes("Preparing the cluster"),
    "after restart");
  expect(await page.evaluate(() => sessionStorage.getItem("unexpected-preparation"))).toBeNull();
  await saveCapture(page, "kubernetes-live-sync", viewport.width, theme, "after-restart");
});
}

type CaptureSnapshot = {
  [field: string]: unknown;
  surface: string;
  snapshot: string | null;
  broken: string | null;
  cpu: Record<string, string | undefined> | null;
  memory: Record<string, string | undefined> | null;
  issue_rows: Array<string | null> | null;
  timeline_rows: string[] | null;
  preparing: number;
  strips: number;
  topbar: number;
  overflow: boolean;
  false_empty: boolean;
};
type CaptureHoldState = {
  surface: string; active: boolean; frozen: CaptureSnapshot | null; frozenUntil: number;
  violations: Array<{ at: string; reasons: string[]; value: CaptureSnapshot }>;
};
declare global {
  interface Window {
    __captureHoldObservation: { state: CaptureHoldState; snapshot: () => CaptureSnapshot; check: () => void };
  }
}
type ObservedIdentity = { uid?: string; kind: string; namespace?: string; name: string };
type ObservedKind = { state?: string; partial?: boolean; error?: string; cycle_failure?: boolean; completed_at?: string; last_attempt_at?: string };
type PublicationCandidate = {
  scope_hash: string; head_revision: string; payload_revision: string; scope: Record<string, string>;
  first_ready_at?: string; kinds: Record<string, ObservedKind>; row_identities?: ObservedIdentity[];
  namespace_coverage?: Record<string, Record<string, ObservedKind>>;
  namespace_row_identities?: Record<string, ObservedIdentity[]>;
};
type DiagnosticSnapshot = PublicationCandidate & { namespace_targets: string[]; namespace_kind_upper: string[] };
type FixtureDiagnostics = {
  observed_at: string; process_id: string | number; expected_physical_uid: string; token_file_stat: unknown;
  observer_budget: { remaining_ms: number };
  after: { observed_at: string; snapshots: DiagnosticSnapshot[] };
  reads: Array<{ at: string; path: string; limit: string; completed_at?: string; monotonic_ms: number; authorization_header_sha256: string }>;
  producer: { events: Array<{ at?: string; stage?: string; reason?: string }> };
};
type CaptureHoldResponse = {
  state: string; elapsed_ms: number; observed_at: string; started_monotonic_ms: number; released_monotonic_ms: number;
  publication_at_start: { snapshots: DiagnosticSnapshot[] };
  requests: Array<{ wave: number; aborted: boolean; status: number; completed_at: string; total_request_ms: number; shape: { json_valid: boolean; items_type: string } }>;
};
type ObservedResponseBody = {
  state?: string; class?: string; kinds?: Record<string, ObservedKind>;
  items?: ObservedIdentity[] | null; counts?: Record<string, number>; sync?: unknown;
};
type UiResponseProof = {
  path: string; at: string; request_at?: string; requested_cluster: string | null; status: number;
  body: ObservedResponseBody; before: FixtureDiagnostics | null; after: FixtureDiagnostics;
};
type PartialAdmissionInput = {
  candidate?: PublicationCandidate | null; originalScope: Pick<PublicationCandidate, "scope_hash" | "scope">;
  initialRevisions: string[]; report?: { status: number; body: ObservedResponseBody } | null;
  reportRevision?: string | null; rowsBeforeRevision?: string | null; rowsAfterRevision?: string | null;
  rows?: ObservedIdentity[] | null; authorizationAt: string;
};
type AdmittedPublication = {
  observed_at: string; render_deadline: number; revision: string; scope: Record<string, string>;
  report: UiResponseProof; workload: UiResponseProof; row_coverage: unknown[];
};

for (const width of [1440, 390]) {
  test(`published capacity, issues and timeline survive a real multi-wave capture hold at ${width}`, async ({ browser }, testInfo) => {
    test.skip(process.env.E2E_LIVE_LOGS_CAPTURE_HOLD !== "1", "requires the isolated hold-only60s request profile");
    test.setTimeout(240_000);
    const viewport = { name: width === 1440 ? "desktop" : "mobile", width, height: width === 1440 ? 900 : 844 };
    const overview = await newPage(browser, viewport as Viewport, "dark");
    await openKubernetes(overview, "overview");
    const issues = await overview.context().newPage();
    await openKubernetes(issues, "issues");
    const timeline = await overview.context().newPage();
    await openKubernetes(timeline, "timeline");
    const surfaces = [{ page: overview, name: "overview" }, { page: issues, name: "issues" }, { page: timeline, name: "timeline" }];
    for (const { page, name } of surfaces) {
      await page.evaluate((surface) => {
        const state: CaptureHoldState = { surface, active: false, frozen: null, frozenUntil: 0, violations: [] };
        const snapshot = () => {
          const panel = document.querySelector("#kubernetes-view-panel");
          const capacity = (title: string) => {
            const heading = [...document.querySelectorAll("h2")].find((element) => element.textContent?.trim() === title);
            return Object.fromEntries([...heading?.closest("section")?.querySelectorAll("dl > div") ?? []].map((element) => [element.querySelector("dt")?.textContent?.trim(), element.querySelector("dd")?.textContent?.trim()]));
          };
          const health = document.querySelector('[aria-label="Cluster health"]');
          return { surface, snapshot: health?.querySelector("p")?.textContent?.trim() ?? null,
            broken: surface === "overview" ? [...health?.querySelectorAll("button") ?? []].map((element) => element.textContent?.trim()).find((text) => /broken$/.test(text ?? "")) ?? null : null,
            cpu: surface === "overview" ? capacity("CPU capacity") : null, memory: surface === "overview" ? capacity("Memory capacity") : null,
            issue_rows: surface === "issues" ? [...document.querySelectorAll('[aria-label="Kubernetes issues"] article[aria-label]')].map((element) => element.getAttribute("aria-label")).sort() : null,
            timeline_rows: surface === "timeline" ? [...document.querySelectorAll('[data-timeline-list] [id^="timeline-row-"]')].map((element) => element.id).sort() : null,
            preparing: document.querySelectorAll("[data-preparing-panel], [data-sync-health]").length,
            strips: document.querySelectorAll("[data-sync-strip]").length,
            topbar: document.querySelectorAll("[data-sync-state]").length,
            overflow: document.documentElement.scrollWidth > innerWidth,
            false_empty: /No broken workloads|No issues match these filters|No changes or crashes in this range|No changes recorded in (the covered part of )?this window/.test(panel?.textContent ?? "") };
        };
        const check = () => {
          if (!state.active) return;
          const value = snapshot();
          const reasons = [];
          if (value.preparing || value.strips || value.false_empty) reasons.push("extra-loading-error-or-empty-surface");
          if (surface === "overview" && (!value.broken || /^0 broken$/.test(value.broken))) reasons.push("lost-broken-count");
          if (surface === "issues" && !value.issue_rows?.length) reasons.push("lost-issues");
          if (surface === "timeline" && !value.timeline_rows?.length) reasons.push("lost-timeline");
          if (state.frozen && performance.now() <= state.frozenUntil) {
            for (const key of ["snapshot", "broken", "cpu", "memory", "issue_rows", "timeline_rows"]) {
              if (JSON.stringify(value[key as keyof typeof value]) !== JSON.stringify(state.frozen[key])) reasons.push(`changed-${key}`);
            }
          }
          if (reasons.length && state.violations.length < 20) state.violations.push({ at: new Date().toISOString(), reasons, value });
        };
        new MutationObserver(check).observe(document, { childList: true, subtree: true, characterData: true, attributes: true });
        window.__captureHoldObservation = { state, snapshot, check };
      }, name);
    }
    const read = async (page: Page) => page.evaluate(() => window.__captureHoldObservation.snapshot());
    const number = (value: string | null | undefined) => Number(value?.match(/\d+(?:\.\d+)?/)?.[0] ?? "NaN");
    await expect.poll(async () => number((await read(overview)).broken)).toBeGreaterThan(0);
    await expect.poll(async () => number((await read(overview)).cpu!.Allocatable)).toBeGreaterThan(0);
    await expect.poll(async () => number((await read(overview)).cpu!.Usage)).toBeGreaterThan(0);
    await expect.poll(async () => number((await read(overview)).memory!.Allocatable)).toBeGreaterThan(0);
    await expect.poll(async () => number((await read(overview)).memory!.Usage)).toBeGreaterThan(0);
    await expect.poll(async () => (await read(issues)).issue_rows!.length).toBeGreaterThan(0);
    await expect.poll(async () => (await read(timeline)).timeline_rows!.length).toBeGreaterThan(0);
    await expect.poll(async () => {
      const response = await overview.request.get(`${controlURL}/fixture-diagnostics`);
      const data: FixtureDiagnostics = await response.json();
      const core = ["Pod", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Event"];
      return data.after.snapshots.some((snapshot: DiagnosticSnapshot) => new Set(core.map((kind) => snapshot.kinds[kind]?.last_attempt_at)).size === 1 && core.every((kind) => {
        const state = snapshot.kinds[kind];
        return state?.state === "ready" && !state.partial && !state.error && Date.now() - Date.parse(state.last_attempt_at!) < 10_000;
      }));
    }, { timeout: 90_000 }).toBe(true);
    const capture = async (phase: string) => {
      for (const { page, name } of surfaces) {
        const value = await read(page);
        expect(value.preparing).toBe(0); expect(value.strips).toBe(0); expect(value.false_empty).toBe(false);
        expect(value.topbar).toBe(1); expect(value.overflow).toBe(false);
        await page.screenshot({ path: capturePath(`capture-hold-${name}`, width, "dark", phase), fullPage: true, animations: "disabled" });
      }
    };
    const before = await Promise.all(surfaces.map(async ({ page, name }) => ({ name, value: await read(page) })));
    await capture("before");
    for (const { page } of surfaces) await page.evaluate(() => { window.__captureHoldObservation.state.active = true; });
    const holdState = async (): Promise<CaptureHoldResponse> => (await overview.request.get(`${controlURL}/capture-hold`)).json();
    let anchor: Array<{ name: string; value: CaptureSnapshot }> = [];
    const samples: unknown[] = [];
    let completed: CaptureHoldResponse | null = null;
    let afterDiagnostics: FixtureDiagnostics | null = null;
    try {
    const armed = await overview.request.post(`${controlURL}/capture-hold/arm`);
    expect(armed.ok()).toBe(true);
    await expect.poll(async () => (await holdState()).state, { timeout: 45_000 }).toBe("holding");
    const started = await holdState();
    const initialHeads = started.publication_at_start.snapshots.map((item: DiagnosticSnapshot) => [item.scope_hash, item.head_revision]);
    anchor = await Promise.all(surfaces.map(async ({ page, name }) => ({ name, value: await read(page) })));
    for (let index = 0; index < surfaces.length; index++) {
      await surfaces[index].page.evaluate(({ value, remaining }) => {
        const state = window.__captureHoldObservation.state;
        state.frozen = value; state.frozenUntil = performance.now() + remaining;
      }, { value: anchor[index].value, remaining: Math.max(0, 60_000 - started.elapsed_ms) });
    }
    let held = started;
    while (true) {
      held = await holdState();
      expect(held.state).toBe("holding");
      const diagnostics: FixtureDiagnostics = await (await overview.request.get(`${controlURL}/fixture-diagnostics`)).json();
      expect(diagnostics.after.snapshots.map((item: DiagnosticSnapshot) => [item.scope_hash, item.head_revision])).toEqual(initialHeads);
      const values = await Promise.all(surfaces.map(async ({ page, name }) => ({ name, value: await read(page) })));
      for (let index = 0; index < values.length; index++) {
        for (const key of ["snapshot", "broken", "cpu", "memory", "issue_rows", "timeline_rows"]) expect(values[index].value[key]).toEqual(anchor[index].value[key]);
        expect(values[index].value.preparing).toBe(0); expect(values[index].value.strips).toBe(0); expect(values[index].value.false_empty).toBe(false);
      }
      samples.push({ elapsed_ms: held.elapsed_ms, at: held.observed_at, heads: initialHeads, values });
      if (held.elapsed_ms >= 60_000) break;
      await overview.waitForTimeout(1000);
    }
    expect(held.elapsed_ms).toBeGreaterThanOrEqual(60_000);
    await capture("held60s");
    await expect.poll(async () => (await holdState()).state, { timeout: 10_000 }).toBe("released");
    await expect.poll(async () => {
      afterDiagnostics = await (await overview.request.get(`${controlURL}/fixture-diagnostics`)).json();
      return afterDiagnostics!.after.snapshots.some((item: DiagnosticSnapshot) => item.head_revision === item.payload_revision && !initialHeads.some((old: string[]) => old[0] === item.scope_hash && old[1] === item.head_revision));
    }, { timeout: 60_000 }).toBe(true);
    for (const current of afterDiagnostics!.after.snapshots) {
      const prior = started.publication_at_start.snapshots.find((item: DiagnosticSnapshot) => item.scope_hash === current.scope_hash);
      expect(current.first_ready_at).toBe(prior!.first_ready_at);
    }
    await expect.poll(async () => (await read(overview)).snapshot, { timeout: 30_000 }).not.toBe(anchor[0].value.snapshot);
    completed = await holdState();
    expect(completed.released_monotonic_ms - completed.started_monotonic_ms).toBeGreaterThanOrEqual(65_000);
    expect(completed.requests.filter((entry: CaptureHoldResponse["requests"][number]) => entry.wave === 1).length).toBe(4);
    expect(completed.requests.some((entry: CaptureHoldResponse["requests"][number]) => entry.wave === 2)).toBe(true);
    for (const request of completed.requests) {
      expect(request.aborted).toBe(false); expect(request.status).toBe(200); expect(request.completed_at).toBeTruthy();
      expect(request.total_request_ms).toBeLessThan(60_000);
      expect(request.shape).toMatchObject({ json_valid: true, items_type: "array" });
    }
    for (const { page } of surfaces) {
      const violations = await page.evaluate(() => window.__captureHoldObservation.state.violations);
      expect(violations).toEqual([]);
    }
    await capture("after");
    } finally {
      const finalHold = await holdState();
      const observations = await Promise.all(surfaces.map(async ({ page, name }) => ({ name, violations: await page.evaluate(() => window.__captureHoldObservation.state.violations) })));
      await testInfo.attach("real-capture-hold-proof", { body: JSON.stringify({ before, anchor, samples, completed: completed ?? finalHold, finalHold, afterDiagnostics, observations, profile: "hold-only60s-client/65s-cycle/55s-per-request; ordinary10s unchanged" }), contentType: "application/json" });
    }
  });
}

function scopedPartialAdmission(input: PartialAdmissionInput) {
  const reasons: string[] = [];
  const candidate = input.candidate;
  const report = input.report?.body;
  const authClass = (value: unknown) => value === "forbidden" || value === "unauthorized";
  if (!candidate || candidate.head_revision !== candidate.payload_revision || input.initialRevisions.includes(candidate.head_revision)) reasons.push("missing-new-stable-commit");
  if (!candidate || candidate.scope_hash !== input.originalScope.scope_hash
    || ["org_id", "cluster_id", "cluster_uid"].some((key) => candidate.scope?.[key] !== input.originalScope.scope[key])) reasons.push("scope-mismatch");
  if (input.report?.status !== 200 || !["ready", "partial"].includes(report?.state as string)
    || authClass(report?.class) || Object.values(report?.kinds ?? {}).some((state: ObservedKind) => state.cycle_failure && authClass(state.error))) reasons.push("whole-auth-or-unknown-report");
  if (input.reportRevision !== candidate?.head_revision || input.rowsBeforeRevision !== candidate?.head_revision || input.rowsAfterRevision !== candidate?.head_revision) reasons.push("unbound-response-revision");
  if (!input.rows?.length) reasons.push("missing-row-proof");
  const identity = (row: ObservedIdentity) => [row.uid, row.kind, row.namespace ?? "", row.name].join("\u0000");
  const committedRows = new Set((candidate?.row_identities ?? []).map(identity));
  for (const row of input.rows ?? []) {
    if (!row.uid || !committedRows.has(identity(row))) { reasons.push("row-not-in-commit"); continue; }
    const global = candidate?.kinds?.[row.kind];
    const scoped = candidate?.namespace_coverage?.[row.namespace ?? ""]?.[row.kind];
    const currentComplete = (state: ObservedKind | undefined) => state?.state === "ready" && !state.partial && !state.error && Date.parse(state.completed_at ?? "") >= Date.parse(input.authorizationAt);
    if (currentComplete(global)) continue;
    const scopedRows = new Set((candidate!.namespace_row_identities?.[row.namespace ?? ""] ?? []).map(identity));
    if (!currentComplete(scoped) || !scopedRows.has(identity(row))) reasons.push("missing-exact-kind-namespace-uid-coverage");
  }
  return { admitted: reasons.length === 0, reasons: [...new Set(reasons)] };
}

const phaseAdmittedCompletion = process.env.E2E_LIVE_LOGS_PHASE_COMPLETION === "1";
test(phaseAdmittedCompletion
  ? "phase-admitted warm authority collection commits then rendered recovery completes"
  : "warm same-scope authority loss clears protected views and recovers without restart", async ({ browser, request }, testInfo) => {
  test.skip(process.env.E2E_LIVE_LOGS_RESTART_CONTROLS !== "1", "requires the existing isolated synthetic authority fixture");
  test.setTimeout(phaseAdmittedCompletion ? 15 * 60_000 : 180_000);
  if (phaseAdmittedCompletion) {
    // Pure observer checks only; none of these fixtures enter app/cache state.
    const row = { uid: "observer-row", kind: "Deployment", namespace: "shop", name: "observer" };
    const candidate = { scope_hash: "observer-scope", head_revision: "new", payload_revision: "new",
      scope: { org_id: "org", cluster_id: "cluster", cluster_uid: "physical" },
      kinds: { Deployment: { state: "partial", error: "namespace_scope", partial: true } }, row_identities: [row],
      namespace_coverage: { shop: { Deployment: { state: "ready", partial: false, completed_at: "2026-10-28T00:00:01Z" } } },
      namespace_row_identities: { shop: [row] } };
    const input = { candidate, originalScope: { scope_hash: candidate.scope_hash, scope: candidate.scope }, initialRevisions: ["old"],
      report: { status: 200, body: { state: "partial", kinds: { Deployment: { state: "partial", error: "namespace_scope" } } } },
      reportRevision: "new", rowsBeforeRevision: "new", rowsAfterRevision: "new", rows: [row], authorizationAt: "2026-10-28T00:00:00Z" };
    expect(scopedPartialAdmission(input).admitted).toBe(true);
    expect(scopedPartialAdmission({ ...input, report: { status: 503, body: { state: "error", class: "unavailable" } } }).admitted).toBe(false);
    expect(scopedPartialAdmission({ ...input, candidate: { ...candidate, namespace_row_identities: {} } }).admitted).toBe(false);
    expect(scopedPartialAdmission({ ...input, report: { status: 200, body: { state: "partial", kinds: { Node: { error: "forbidden", cycle_failure: true } } } } }).admitted).toBe(false);
    expect(scopedPartialAdmission({ ...input, rows: [{ ...row, namespace: "other" }] }).admitted).toBe(false);
    await testInfo.attach("observer-negative-self-checks", { body: JSON.stringify({ authorized_exact_scoped_partial: true, unknown_fenced: true, missing_uid_proof_fenced: true, whole_cycle_auth_fenced: true, foreign_namespace_fenced: true }), contentType: "application/json" });
  }
  const page = await newPage(browser, viewports[0], "dark");
  const passiveSamples: FixtureDiagnostics[] = [];
  const uiTraffic: UiResponseProof[] = [];
  const passiveErrors: string[] = [];
  const samplePassive = async () => {
    const response = await page.request.get(`${controlURL}/fixture-diagnostics`, { timeout: 5000 });
    expect(response.ok()).toBe(true);
    const value: FixtureDiagnostics = await response.json();
    passiveSamples.push(value);
    if (passiveSamples.length > 128) passiveSamples.shift();
    return value;
  };
  const uiRequestSnapshots = new WeakMap<import("@playwright/test").Request, { at: string; previous: FixtureDiagnostics | undefined; pending: Promise<FixtureDiagnostics | null> }>();
  if (phaseAdmittedCompletion) {
    await samplePassive();
    page.on("request", (entry) => {
      const path = new URL(entry.url()).pathname;
      if (!["/api/admin/kubernetes/sync", "/api/admin/kubernetes/workloads"].includes(path)) return;
      const at = new Date().toISOString();
      const previous = passiveSamples.at(-1);
      const pending = samplePassive().catch(() => { passiveErrors.push("request-bracket-unavailable"); return null; });
      uiRequestSnapshots.set(entry, { at, previous, pending });
    });
    page.on("response", (response) => {
      const path = new URL(response.url()).pathname;
      if (!["/api/admin/kubernetes/sync", "/api/admin/kubernetes/workloads"].includes(path)) return;
      void (async () => {
        const at = new Date().toISOString();
        const origin = uiRequestSnapshots.get(response.request());
        const body: ObservedResponseBody = await response.json();
        const requestBracket = await origin?.pending;
        const before = [origin?.previous, requestBracket].filter((item) => item && item.after.observed_at <= at).sort((a, b) => b!.after.observed_at.localeCompare(a!.after.observed_at))[0] ?? null;
        const after = await samplePassive();
        const identities = path.endsWith("/workloads") && response.ok() ? (body.items ?? []).map((row: ObservedIdentity) => ({ uid: row.uid, kind: row.kind, namespace: row.namespace ?? "", name: row.name })) : null;
        uiTraffic.push({ path, at, request_at: origin?.at, requested_cluster: new URL(response.url()).searchParams.get("cluster"), status: response.status(),
          body: path.endsWith("/sync") ? body : response.ok() ? { items: identities, counts: body.counts, sync: body.sync } : body,
          before, after });
      })().catch(() => { passiveErrors.push("ui-response-bracket-unavailable"); });
    });
  }
  await openKubernetes(page, "resources");
  await selectView(page, "Workloads");
  const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
  await expect.poll(() => rows.count()).toBeGreaterThan(0);
  const before = await realSyncReport(request);
  expect(before.state).toBe("ready");
  expect(before.first_ready_at).toBeTruthy();
  await page.evaluate(() => {
    new MutationObserver(() => {
      if (document.querySelector("[data-preparing-panel]")) sessionStorage.setItem("warm-authority-preparing-flash", "true");
    }).observe(document, { childList: true, subtree: true });
  });
  const window = `since=${encodeURIComponent(new Date(Date.now() - 3600_000).toISOString())}&until=${encodeURIComponent(new Date().toISOString())}`;
  const paths = [
    `/api/admin/kubernetes/workloads?cluster=${cluster}&limit=20`,
    "/api/admin/kubernetes/workloads?limit=20",
    `/api/admin/kubernetes/issues?cluster=${cluster}&limit=20`,
    `/api/admin/kubernetes/issues?cluster=${cluster}&${window}&limit=20`,
    `/api/admin/kubernetes/timeline?cluster=${cluster}&${window}&limit=20`,
  ];
  for (const path of paths.slice(0, 4)) {
    const response = await page.request.get(path);
    expect(response.ok()).toBe(true);
    const body = await response.json();
    expect(body.items.length).toBeGreaterThan(0);
    if (phaseAdmittedCompletion && path.includes("/workloads")) {
      expect(body.items.length).toBe(20);
      expect(Object.values(body.counts).reduce<number>((sum, value) => sum + Number(value), 0)).toBe(74);
    }
  }
  await saveCapture(page, "warm-authority", 1440, "dark", "published");
  // Same process, token file, physical UID and query scope throughout.
  // No restart, token rotation, Refresh click or browser route interception.
  expect((await page.request.post(`${controlURL}/fixture-phase/denied`)).ok()).toBe(true);
  await expect.poll(async () => {
    const report = await realSyncReport(request);
    return report.state === "error" && (report.failing ?? []).some((item) => item.class === "forbidden");
  }, { timeout: 60_000 }).toBe(true);
  const failed = await realSyncReport(request);
  expect(failed.first_ready_at).toBe(before.first_ready_at);
  expect(failed.failing_kinds).toBeGreaterThan(0);
  const errors = [];
  for (const path of paths) {
    const response = await page.request.get(path);
    const body = await response.json();
    errors.push({ at: new Date().toISOString(), path, status: response.status(), retry_after: response.headers()["retry-after"] ?? null, body: response.ok() ? { items: body.items?.length, sync: body.sync } : body });
    expect.soft(response.status(), `terminal forbidden ${path}`).toBe(403);
    expect.soft(body).toMatchObject({ code: "cluster_permission_denied", retryable: false });
    expect.soft(body.items).toBeUndefined();
  }
  await testInfo.attach("warm-current-authority-http", { body: JSON.stringify({ first_ready_at: before.first_ready_at, failed, errors }), contentType: "application/json" });
  await expect(page.locator('[data-sync-state="failed"]')).toHaveText("Failed", { timeout: 20_000 });
  await expect(rows).toHaveCount(0);
  await expect(page.locator("#kubernetes-view-panel")).not.toContainText("bulk-app");
  await expect(page.getByText("No workloads in this scope.", { exact: true })).toHaveCount(0);
  const notice = page.locator('[data-sync-strip="failed"]');
  await expect(notice).toContainText("Cluster sync failed");
  await expect(notice).toContainText("permission denied");
  await saveCapture(page, "warm-authority", 1440, "dark", "forbidden");
  // Keep the asserted neutral notice as text; a separate element screenshot
  // can detach during the real query refresh and must not abort recovery checks.
  await testInfo.attach("warm-authority-visible-notice", { body: await notice.innerText(), contentType: "text/plain" });
  const fencedReads: string[] = [];
  const observeFencedRead = (entry: import("@playwright/test").Request) => {
    const path = new URL(entry.url()).pathname;
    if (path.startsWith("/api/admin/kubernetes/")) fencedReads.push(path);
  };
  page.on("request", observeFencedRead);
  const statusPoll = await page.waitForResponse((response) => new URL(response.url()).pathname === "/api/admin/kubernetes/sync" && response.status() === 200, { timeout: 10_000 });
  expect((await statusPoll.json()).state).toBe("error");
  page.off("request", observeFencedRead);
  expect(fencedReads).toContain("/api/admin/kubernetes/sync");
  expect(fencedReads.filter((path) => path !== "/api/admin/kubernetes/sync")).toEqual([]);
  await testInfo.attach("protected-fence-status-only-poll", { body: JSON.stringify(fencedReads), contentType: "application/json" });
  const audit = await (await page.request.get(`${controlURL}/fixture-authority`)).json();
  expect(audit.identity_uid).toBe("live-logs-physical-cluster");
  expect(audit.namespace_list_uid).toBe(audit.identity_uid);
  // Natural cached discovery need not perform another discovery request:
  // require an actual material/identity denial, not forced cache expiry.
  expect(audit.reads.some((entry: { phase: string; path: string; status: number }) => entry.phase === "denied" && ["/api/v1/pods", "/apis/apps/v1/deployments", "/api/v1/namespaces/kube-system"].includes(entry.path) && entry.status === 403)).toBe(true);
  await testInfo.attach("warm-authority-phase-audit", { body: JSON.stringify(audit), contentType: "application/json" });
  const beforeAuthorization = await page.request.get(`${controlURL}/fixture-diagnostics`);
  const preAuthorization: FixtureDiagnostics = await beforeAuthorization.json();
  await testInfo.attach("pre-reauthorization-passive-diagnostics", { body: JSON.stringify(preAuthorization), contentType: "application/json" });
  if (phaseAdmittedCompletion) {
    expect(preAuthorization.observer_budget?.remaining_ms).toBeGreaterThan(0);
    const snapshots = preAuthorization.after.snapshots;
    const namespaces = [...new Set(snapshots.flatMap((item: { namespace_targets: string[] }) => item.namespace_targets))];
    const kindUpper = Math.max(...snapshots.map((item: { namespace_kind_upper: string[] }) => item.namespace_kind_upper.length));
    await testInfo.attach("completion-budget-derivation", { body: JSON.stringify({
      observer: preAuthorization.observer_budget, namespace_targets: namespaces, namespace_count: namespaces.length,
      namespaced_kind_upper: kindUpper, scoped_request_upper: namespaces.length * kindUpper,
      historical_observed_kinds: 15, historical_additional_reads: 6, material_reads_per_second: 2,
      paced_work_estimate_ms: (namespaces.length * kindUpper + 6) / 2 * 1000,
      qualification: "Work estimate only, not a deadline/SLA; actual scoped requests/pages observed passively. Earliest pre-launch observer cap/producer cancellation wins. Render60s is truncated by remaining observer budget.",
    }), contentType: "application/json" });
  }
  const authorization = await page.request.post(`${controlURL}/fixture-phase/authorized`);
  expect(authorization.ok()).toBe(true);
  const authorizationAck = await authorization.json();
  await testInfo.attach("reauthorization-transition", { body: JSON.stringify(authorizationAck), contentType: "application/json" });
  let remainingObserverMs = preAuthorization.observer_budget?.remaining_ms ?? 60_000;
  let admittedPublication: AdmittedPublication | null = null;
  if (phaseAdmittedCompletion) {
    const initialRevisions = new Set(preAuthorization.after.snapshots.map((item: { head_revision: string }) => item.head_revision));
    const originalScope = preAuthorization.after.snapshots.find((item: DiagnosticSnapshot) => item.scope.cluster_uid === preAuthorization.expected_physical_uid)!;
    expect(originalScope).toBeTruthy();
    const initialCredentialHashes = new Set(preAuthorization.reads.map((entry: FixtureDiagnostics["reads"][number]) => entry.authorization_header_sha256));
    const stableResponseRevision = (record: UiResponseProof | null | undefined, scopeHash: string) => {
      if (!record?.before || !record?.after || record.before.after.observed_at > record.at || record.after.after.observed_at < record.at) return null;
      const before = record.before.after.snapshots.find((item: DiagnosticSnapshot) => item.scope_hash === scopeHash);
      const after = record.after.after.snapshots.find((item: DiagnosticSnapshot) => item.scope_hash === scopeHash);
      return before && after && before.head_revision === before.payload_revision && before.head_revision === after.head_revision && after.head_revision === after.payload_revision ? after.head_revision : null;
    };
    const collectionTimeline: unknown[] = [];
    let provisionalPublicationAt: string | null = null;
    let provisionalRenderDeadline = 0;
    const protectedDuringCollection: Array<{ at: string; path: string }> = [];
    const collectionFenceViolations: unknown[] = [];
    const observeProtectedDuringCollection = (entry: import("@playwright/test").Request) => {
      const path = new URL(entry.url()).pathname;
      if (path.startsWith("/api/admin/kubernetes/") && path !== "/api/admin/kubernetes/sync") protectedDuringCollection.push({ at: new Date().toISOString(), path });
    };
    page.on("request", observeProtectedDuringCollection);
    let latestCollection: FixtureDiagnostics | null = null;
    try {
      const collectionTimeout = Math.max(1, Math.floor(preAuthorization.observer_budget.remaining_ms));
      await expect.poll(async () => {
        latestCollection = await samplePassive();
        remainingObserverMs = latestCollection.observer_budget.remaining_ms;
        if (remainingObserverMs <= 0) throw new Error("Pre-launch observer cap reached; no collection extension");
        expect(latestCollection.process_id).toBe(authorizationAck.process_id);
        const postReads = latestCollection.reads.filter((entry: { monotonic_ms: number }) => entry.monotonic_ms >= authorizationAck.monotonic_ms);
        const scopePairs = new Set(postReads.filter((entry: { path: string; limit: string; completed_at?: string }) => entry.limit === "500" && entry.completed_at && /\/namespaces\/[^/]+\/[^/]+$/.test(entry.path)).map((entry: { path: string }) => entry.path));
        const stageEvents = latestCollection.producer.events.filter((event: { at?: string }) => event.at && Date.parse(event.at) >= Date.parse(authorizationAck.at));
        const canceledOrFailed = stageEvents.find((event: { stage?: string; reason?: string }) => event.stage === "namespace" && event.reason !== "ready");
        if (canceledOrFailed) throw new Error(`Namespace collection ended unsuccessfully: ${canceledOrFailed.reason}`);
        expect(latestCollection.token_file_stat).toEqual(preAuthorization.token_file_stat);
        expect(latestCollection.reads.every((entry: FixtureDiagnostics["reads"][number]) => initialCredentialHashes.has(entry.authorization_header_sha256))).toBe(true);
        const committed = latestCollection.after.snapshots.find((item: DiagnosticSnapshot) => !initialRevisions.has(item.head_revision)
          && item.head_revision === item.payload_revision && item.scope_hash === originalScope.scope_hash
          && ["org_id", "cluster_id", "cluster_uid"].every((key) => item.scope[key] === originalScope.scope[key]));
        const postUi = uiTraffic.filter((item) => item.at >= authorizationAck.at && [null, cluster].includes(item.requested_cluster));
        const report = committed ? postUi.filter((item) => item.path.endsWith("/sync") && stableResponseRevision(item, committed.scope_hash) === committed.head_revision).at(-1) : null;
        const workload = committed ? postUi.filter((item) => item.path.endsWith("/workloads") && item.status === 200 && item.body.items?.length && stableResponseRevision(item, committed.scope_hash) === committed.head_revision).at(-1) : null;
        const admission = scopedPartialAdmission({ candidate: committed, originalScope, initialRevisions: [...initialRevisions],
          report, reportRevision: report && stableResponseRevision(report, originalScope.scope_hash),
          rowsBeforeRevision: workload && stableResponseRevision(workload, originalScope.scope_hash),
          rowsAfterRevision: workload && stableResponseRevision(workload, originalScope.scope_hash), rows: workload?.body.items,
          authorizationAt: authorizationAck.at });
        const knownCurrentAuthority = committed && report && !admission.reasons.some((reason) => ["missing-new-stable-commit", "scope-mismatch", "whole-auth-or-unknown-report"].includes(reason));
        if (knownCurrentAuthority && !provisionalPublicationAt) {
          // This starts an EARLIER render/proof deadline, not acceptance or a
          // grant. Actual UI row/UID proof is still mandatory before admission.
          provisionalPublicationAt = new Date().toISOString();
          provisionalRenderDeadline = Date.parse(provisionalPublicationAt) + Math.min(60_000, Math.floor(remainingObserverMs));
        }
        if (provisionalRenderDeadline && Date.now() > provisionalRenderDeadline) throw new Error("Scoped commit observed but passive row/render proof did not complete within the original 60s window");
        collectionTimeline.push({ at: latestCollection.observed_at, remaining_ms: remainingObserverMs,
          observed_postauth_reads: postReads.length, observed_completed_scope_pairs: scopePairs.size,
          last_path: postReads.at(-1)?.path, last_response_at: postReads.at(-1)?.at,
          revisions: latestCollection.after.snapshots.map((item: { head_revision: string }) => item.head_revision),
          stages: stageEvents, committed_revision: committed?.head_revision ?? null, admission,
          raw_report_state: report?.body.state, observed_ui_report: !!report, observed_ui_workloads: !!workload });
        if (admission.admitted) {
          admittedPublication = { observed_at: provisionalPublicationAt ?? new Date().toISOString(), render_deadline: provisionalRenderDeadline, revision: committed!.head_revision, scope: committed!.scope, report, workload,
            row_coverage: workload!.body.items!.map((row: ObservedIdentity) => ({ ...row, global: committed!.kinds[row.kind], scoped: committed!.namespace_coverage?.[row.namespace!]?.[row.kind] })) } as AdmittedPublication;
          return true;
        }
        if (committed) {
          const observedUnboundRows = postUi.filter((item) => item.path.endsWith("/workloads") && item.status === 200 && item.body.items?.length).at(-1);
          if (report && observedUnboundRows && !workload) throw new Error("Observed workload response lacks a stable same-revision passive bracket; no admission");
          // A completed scoped-partial commit is not unfinished collection.
          // Await only actual passive report/row proof; never declare success
          // from the UI label or authorize an extra protected test request.
          if (report && workload) throw new Error(`Scoped commit admission failed: ${admission.reasons.join(",")}`);
          return false;
        }
        // No protected wakeup or Refresh while collection remains unpublished.
        const failedLabels = await page.locator('[data-sync-state="failed"]').count();
        const protectedRows = await rows.count();
        const healthyEmpty = await page.getByText("No workloads in this scope.", { exact: true }).count();
        if (protectedDuringCollection.length || failedLabels !== 1 || protectedRows !== 0 || healthyEmpty !== 0) {
          collectionFenceViolations.push({ at: latestCollection.observed_at, failedLabels, protectedRows, healthyEmpty, protected_requests: [...protectedDuringCollection] });
        }
        expect(collectionFenceViolations).toEqual([]);
        return false;
      }, { timeout: collectionTimeout, intervals: [1000, 2000] }).toBe(true);
    } finally {
      page.off("request", observeProtectedDuringCollection);
      await testInfo.attach("phase-collection-protected-ui-requests", { body: JSON.stringify({ requests: protectedDuringCollection, violations: collectionFenceViolations }), contentType: "application/json" });
      await testInfo.attach("phase-collection-progress", { body: JSON.stringify(collectionTimeline), contentType: "application/json" });
      await testInfo.attach("phase-collection-final-passive", { body: JSON.stringify(latestCollection), contentType: "application/json" });
      await testInfo.attach("passive-ui-report-and-row-proofs", { body: JSON.stringify({ responses: uiTraffic, errors: passiveErrors }), contentType: "application/json" });
      await testInfo.attach("admitted-scoped-publication", { body: JSON.stringify(admittedPublication), contentType: "application/json" });
    }
    expect(collectionFenceViolations).toEqual([]);
  }
  const renderedRecoveryDeadline = phaseAdmittedCompletion ? admittedPublication!.render_deadline : Date.now() + 60_000;
  const recoveryPolls: unknown[] = [];
  let lastRecoveryReport: unknown = null;
  try {
    if (phaseAdmittedCompletion) {
      // Admission already used the actual existing UI /sync response. Partial
      // is usable only with the complete scoped row proof above, not UI text.
      expect(admittedPublication).toBeTruthy();
      lastRecoveryReport = { at: admittedPublication!.report.at, status: admittedPublication!.report.status, body: admittedPublication!.report.body, source: "passive-existing-ui-poll" };
    } else {
    await expect.poll(async () => {
      const response = await page.request.get(`/api/admin/kubernetes/sync?cluster=${encodeURIComponent(cluster)}`);
      const body = await response.json();
      lastRecoveryReport = { at: new Date().toISOString(), status: response.status(), retry_after: response.headers()["retry-after"] ?? null, body };
      recoveryPolls.push({ at: new Date().toISOString(), status: response.status(), state: body.state, class: body.class,
        failing_kinds: body.failing_kinds, pending_kinds: body.pending_kinds, retry_after: response.headers()["retry-after"] ?? null });
      return response.ok() ? body.state : `http_${response.status()}`;
    }, { timeout: 60_000 }).toBe("ready");
    }
  } catch (error) {
    // Passive metadata/observed upstream response shapes only: no additional
    // protected reads, identity re-probes, restart or recovery wakeup.
    await testInfo.attach("postauth-last-full-sync-report", { body: JSON.stringify(lastRecoveryReport), contentType: "application/json" });
    await testInfo.attach("postauth-status-poll-attempts", { body: JSON.stringify(recoveryPolls), contentType: "application/json" });
    try {
      const diagnostics = await page.request.get(`${controlURL}/fixture-diagnostics`, { timeout: 5000 });
      await testInfo.attach("postauth-failure-passive-diagnostics", { body: JSON.stringify(await diagnostics.json()), contentType: "application/json" });
    } catch {
      await testInfo.attach("postauth-passive-diagnostics-unavailable", { body: "Passive metadata capture unavailable; original recovery failure retained.", contentType: "text/plain" });
    }
    throw error;
  }
  await testInfo.attach("postauth-last-full-sync-report", { body: JSON.stringify(lastRecoveryReport), contentType: "application/json" });
  await testInfo.attach("postauth-status-poll-attempts", { body: JSON.stringify(recoveryPolls), contentType: "application/json" });
  if (phaseAdmittedCompletion) {
    await expect.poll(() => rows.count(), { timeout: Math.max(1, renderedRecoveryDeadline - Date.now()) }).toBe(20);
    const projectedRows = admittedPublication!.workload.body.items!;
    expect(projectedRows).toHaveLength(20);
    expect(Object.values(admittedPublication!.workload.body.counts!).reduce<number>((sum, value) => sum + Number(value), 0)).toBe(74);
    // A row is named "name, namespace, kind, status"; the identity is the first three parts.
    const expectedLabels = projectedRows.map((row: ObservedIdentity) => `${row.name}, ${row.namespace || "cluster scope"}, ${row.kind}`).sort();
    const renderedLabels = await rows.locator("button.kubernetes-list-row--workload").evaluateAll((items) => items.map((item) => (item.getAttribute("aria-label") ?? "").split(", ").slice(0, 3).join(", ")).sort());
    expect(new Set(expectedLabels).size).toBe(20);
    expect(renderedLabels).toEqual(expectedLabels);
    const recoveredHistoryCounts = [];
    for (const path of [paths[2], paths[3]]) {
      const response = await page.request.get(path, { timeout: Math.max(1, renderedRecoveryDeadline - Date.now()) });
      expect(response.ok()).toBe(true);
      const body = await response.json();
      expect(body.items.length).toBeGreaterThan(0);
      recoveredHistoryCounts.push({ path, status: response.status(), items: body.items.length });
    }
    expect(Date.now()).toBeLessThanOrEqual(renderedRecoveryDeadline);
    await testInfo.attach("phase-admitted-rendered-recovery", { body: JSON.stringify({ rows: await rows.count(), row_identities: projectedRows, rendered_labels: renderedLabels, history: recoveredHistoryCounts, raw_report_state: admittedPublication!.report.body.state, revision: admittedPublication!.revision, remaining_render_ms: renderedRecoveryDeadline - Date.now() }), contentType: "application/json" });
  } else {
    await expect.poll(() => rows.count(), { timeout: 30_000 }).toBeGreaterThan(0);
  }
  expect((await realSyncReport(request)).first_ready_at).toBe(before.first_ready_at);
  await expect(page.locator('[data-sync-state="failed"]')).toHaveCount(0);
  expect(await page.evaluate(() => sessionStorage.getItem("warm-authority-preparing-flash"))).toBeNull();
  await saveCapture(page, "warm-authority", 1440, "dark", "recovered-without-restart");
});

test("restart authority, physical identity and complete-empty controls", async ({ browser, request }, testInfo) => {
  test.skip(process.env.E2E_LIVE_LOGS_RESTART_CONTROLS !== "1", "requires the existing isolated synthetic authority fixture");
  test.setTimeout(300_000);
  const page = await newPage(browser, viewports[0], "light");
  await openKubernetes(page, "resources");
  await selectView(page, "Workloads");
  const rows = () => page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
  const phase = async (value: string) => {
    const response = await page.request.post(`${controlURL}/fixture-phase/${value}`);
    expect(response.ok()).toBe(true);
  };
  const restart = async () => {
    const response = await page.request.post(`${controlURL}/restart`, { timeout: 120_000 });
    expect(response.ok()).toBe(true);
  };
  const scopedReads = async () => {
    const answers = [];
    for (const scope of [`cluster=${encodeURIComponent(cluster)}&`, ""]) {
      const path = `/api/admin/kubernetes/workloads?${scope}limit=20`;
      const response = await page.request.get(path);
      const body = await response.json();
      answers.push({ path, status: response.status(), body, retry_after: response.headers()["retry-after"] ?? null });
    }
    return answers;
  };
  const recovered = async () => {
    await expect.poll(async () => {
      const response = await page.request.get(`/api/admin/kubernetes/workloads?cluster=${cluster}&limit=20`);
      return response.ok() ? (await response.json()).items.length : 0;
    }, { timeout: 60_000 }).toBeGreaterThan(0);
  };
  const attachErrors = async (name: string, answers: Awaited<ReturnType<typeof scopedReads>>) => {
    // Only error envelopes are attached, never protected success payloads.
    await testInfo.attach(name, { body: JSON.stringify(answers.map(({ path, status, body, retry_after }) => ({ path, status, retry_after, body: status >= 400 ? body : { items: body.items?.length, sync: body.sync } }))), contentType: "application/json" });
  };
  await expect.poll(() => rows().count()).toBeGreaterThan(0);
  const identityResponse = await page.request.get(`${controlURL}/fixture-authority`);
  const identity = await identityResponse.json();
  expect(identity.identity_uid).toBe("live-logs-physical-cluster");
  expect(identity.namespace_list_uid).toBe(identity.identity_uid);
  const missing = await page.request.get(`/api/admin/kubernetes/workloads/Pod/definitely-absent?cluster=${cluster}&namespace=payments`);
  expect(missing.status()).toBe(404);
  expect(await missing.json()).toMatchObject({ code: "resource_unavailable", retryable: false });

  await phase("denied");
  await restart();
  // Admit the read only once the denied producer has stored its failed cycle.
  await expect.poll(async () => {
    const report = await realSyncReport(request);
    return report.state === "error" && (report.failing ?? []).some((item) => item.class === "forbidden");
  }, { timeout: 30_000 }).toBe(true);
  const denied = await scopedReads();
  for (const answer of denied) {
    expect(answer.status).toBe(403);
    expect(answer.body).toMatchObject({ code: "cluster_permission_denied", retryable: false });
  }
  await attachErrors("stored-cycle-permission-denial", denied);
  const deniedOverview = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/admin/kubernetes/overview" && response.status() === 403);
  await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
  await (await deniedOverview).finished();
  await page.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
  await expect(page.locator('[data-sync-state="failed"]')).toHaveText("Failed");
  await expect(rows()).toHaveCount(0);
  await expect(page.locator("#kubernetes-view-panel")).not.toContainText("bulk-app");
  await expect(page.getByLabel("Loading Kubernetes overview", { exact: true })).toHaveCount(0);
  await expect(page.locator('[data-sync-strip="failed"]')).toBeVisible();
  await expect(page.locator('[data-sync-strip="failed"]')).toContainText("Cluster sync failed");
  await saveCapture(page, "restart-controls", 1440, "light", "permission-denied");

  await phase("authorized");
  await restart();
  await recovered();
  await phase("identity-missing");
  await restart();
  const missingIdentity = await scopedReads();
  for (const answer of missingIdentity) {
    expect(answer.status).toBe(404);
    expect(answer.body).toMatchObject({ code: "resource_unavailable", retryable: false });
    expect(answer.body.items).toBeUndefined();
  }
  await attachErrors("missing-physical-identity", missingIdentity);

  await phase("identity-changed");
  await restart();
  const changed = await scopedReads();
  for (const answer of changed) {
    expect(answer.status).toBe(503);
    expect(answer.body.items).toBeUndefined();
    expect(["connector_unreachable", "inventory_not_ready"]).toContain(answer.body.code);
    expect(answer.body.retryable).toBe(true);
  }
  await attachErrors("changed-physical-identity-no-replay", changed);
  const changedIdentity = await (await page.request.get(`${controlURL}/fixture-authority`)).json();
  expect(changedIdentity.identity_uid).toBe("live-logs-replacement-physical-cluster");
  expect(changedIdentity.namespace_list_uid).toBe(changedIdentity.identity_uid);
  await phase("authorized");
  await restart();
  await recovered();
  await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
  await expect.poll(() => rows().count()).toBeGreaterThan(0);
  const capture = await (await page.request.get(`${controlURL}/restart-provenance`)).json();
  expect(capture.after.snapshots.some((item: { scope: { cluster_uid?: string } }) => item.scope.cluster_uid === "live-logs-replacement-physical-cluster")).toBe(true);
  await testInfo.attach("fresh-replacement-identity-capture", { body: JSON.stringify(capture), contentType: "application/json" });
  await saveCapture(page, "restart-controls", 1440, "light", "recollected-new-identity");

  const window = `since=${encodeURIComponent(new Date(Date.now() - 3600_000).toISOString())}&until=${encodeURIComponent(new Date().toISOString())}`;
  const historicalPath = `/api/admin/kubernetes/issues?cluster=${cluster}&${window}&limit=100`;
  await expect.poll(async () => {
    const response = await page.request.get(historicalPath);
    return response.ok() ? (await response.json()).items.length : 0;
  }, { timeout: 30_000 }).toBeGreaterThan(0);
  await phase("empty");
  await restart();
  await expect.poll(async () => {
    const response = await page.request.get(`/api/admin/kubernetes/workloads?cluster=${cluster}&limit=20`);
    if (!response.ok()) return false;
    const body = await response.json();
    return body.items.length === 0 && body.sync.state === "ready" && Object.values(body.counts).every((value) => value === 0);
  }, { timeout: 60_000 }).toBe(true);
  await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
  await expect(rows()).toHaveCount(0);
  await expect(page.getByText("No workloads in this scope.", { exact: true })).toBeVisible();
  const historical = await page.request.get(historicalPath);
  expect(historical.ok()).toBe(true);
  expect((await historical.json()).items.length).toBeGreaterThan(0);
  await saveCapture(page, "restart-controls", 1440, "light", "complete-empty-retains-history");
  const audit = await (await page.request.get(`${controlURL}/fixture-authority`)).json();
  await testInfo.attach("synthetic-authority-phase-audit", { body: JSON.stringify(audit), contentType: "application/json" });
});

// ===========================================================================
// A background resync keeps the rows and the Related tab on screen.
// The per-view `syncing` envelope is a labelled fixture layered over the real
// rows; first_ready_at is the stack's real value, which is the condition the
// founder complained about.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Background resync ${viewport.width} ${theme}`, async ({ browser }) => {
      test.setTimeout(180_000);
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "resources");
      await selectView(page, "Workloads");
      const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
      await expect.poll(async () => rows.count(), { timeout: 45_000 }).toBeGreaterThan(5);
      const rowsBefore = await rows.count();

      // Related has real content before anything is forced.
      await openWorkloadLogs(page, bulkDeployment);
      await openDrawerTab(page, "related", "Related");
      const related = drawer(page).locator('section[aria-label="Related resources"]');
      await expect(related).toBeVisible({ timeout: 30_000 });
      await expect.poll(async () => (await related.innerText()).trim().length, { timeout: 30_000 }).toBeGreaterThan(20);
      const relatedBefore = (await related.innerText()).replace(/\s+/g, " ").trim();
      // The drawer's backdrop covers the top bar, so close it before pressing
      // the page's own Refresh control.
      await closeDrawer(page);

      let forcedWorkloads = 0;
      let forcedRelated = 0;
      await page.route((url) => url.pathname === "/api/admin/kubernetes/workloads", async (route) => {
        const response = await route.fetch();
        const body = await response.json() as Record<string, unknown>;
        forcedWorkloads++;
        await route.fulfill({ response, json: { ...body, sync: { state: "syncing", age_s: 2, partial: false, pending: ["Pod"] } } });
      });
      await page.route((url) => url.pathname === "/api/admin/kubernetes/graph/related", async (route) => {
        const response = await route.fetch();
        const body = await response.json() as Record<string, unknown>;
        forcedRelated++;
        await route.fulfill({ response, json: { ...body, sync: { state: "syncing", age_s: 2, partial: false } } });
      });

      await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
      await expect.poll(() => forcedWorkloads, { timeout: 20_000 }).toBeGreaterThan(0);
      await page.waitForTimeout(800);
      const rowsAfter = await rows.count();
      const skeletons = await page.getByRole("region", { name: "Workloads", exact: true }).locator(".sk").count();
      soft("background-resync", viewport.width, theme, "Workloads rows stay during a forced per-view syncing",
        rowsAfter > 0 && rowsAfter >= Math.min(5, rowsBefore) && skeletons === 0,
        { rowsBefore, rowsAfter, skeletons });
      soft("background-resync", viewport.width, theme, "no Preparing panel replaces the Workloads view",
        (await page.locator("[data-sync-health]").count()) === 0 && !(await page.locator("body").innerText()).includes("Preparing the cluster"),
        "preparing");
      await saveCapture(page, "kubernetes-live-resync", viewport.width, theme, "workloads-syncing");

      // Re-open Related: the same rows are already in hand and must come back
      // unchanged, with no skeleton while the view settles.
      await openWorkloadLogs(page, bulkDeployment);
      await openDrawerTab(page, "related", "Related");
      const relatedAgain = drawer(page).locator('section[aria-label="Related resources"]');
      await expect(relatedAgain).toBeVisible({ timeout: 20_000 });
      await expect.poll(async () => (await relatedAgain.innerText()).trim().length, { timeout: 20_000 }).toBeGreaterThan(20);
      const relatedAfter = (await relatedAgain.innerText()).replace(/\s+/g, " ").trim();
      soft("background-resync", viewport.width, theme, "Related keeps its content during the forced syncing",
        relatedAfter.length > 20 && relatedAfter === relatedBefore,
        { before: relatedBefore.slice(0, 200), after: relatedAfter.slice(0, 200) });
      soft("background-resync", viewport.width, theme, "Related shows no loading skeleton or Preparing panel",
        (await relatedAgain.locator('[aria-label="Loading related resources"]').count()) === 0
          && (await relatedAgain.locator(".sk").count()) === 0
          && (await relatedAgain.locator("[data-sync-health]").count()) === 0,
        "related");
      await saveCapture(page, "kubernetes-live-resync", viewport.width, theme, "related-syncing");
      await closeDrawer(page);

      // A fresh related query with the per-view envelope forced to syncing:
      // first_ready_at is set, so the tab renders the related content and never
      // a skeleton or the Preparing panel.
      await openWorkloadLogs(page, "long-container-app");
      await openDrawerTab(page, "related", "Related");
      await expect.poll(() => forcedRelated, { timeout: 20_000 }).toBeGreaterThan(0);
      const freshRelated = drawer(page).locator('section[aria-label="Related resources"]');
      await expect(freshRelated).toBeVisible({ timeout: 20_000 });
      await expect.poll(async () => (await freshRelated.innerText()).trim().length, { timeout: 20_000 }).toBeGreaterThan(20);
      soft("background-resync", viewport.width, theme, "a fresh Related read with a syncing envelope still renders its content",
        (await freshRelated.locator('[aria-label="Loading related resources"]').count()) === 0
          && (await freshRelated.locator(".sk").count()) === 0
          && (await freshRelated.locator("[data-sync-health]").count()) === 0,
        "fresh related");
      await saveCapture(page, "kubernetes-live-resync", viewport.width, theme, "related-fresh-syncing");
    });
  }
}

// ===========================================================================
// Returning to the newest line by scrolling resumes following, with no
// Jump press and no lost tail.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Scroll down resumes follow ${viewport.width} ${theme}`, async ({ browser }) => {
      test.setTimeout(120_000);
      const page = await newPage(browser, viewport, theme, { "scroll-pod": "bulk" });
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "scroll-pod");
      const logs = podLogs(page);
      const output = logOutput(page);
      await waitStatus(page, "Live");
      await expect.poll(async () => output.locator("[data-log-key]").count(), { timeout: 20_000 }).toBeGreaterThanOrEqual(300);
      await output.evaluate((element) => { element.scrollTop = element.scrollHeight; element.dispatchEvent(new Event("scroll", { bubbles: true })); });
      await page.waitForTimeout(300);
      soft("follow-resume", viewport.width, theme, "at the newest line there is no Jump", await logs.getByRole("button", { name: "Jump to latest", exact: true }).count() === 0, "count");

      await output.hover();
      await page.mouse.wheel(0, -6000);
      await expect(logs.getByRole("button", { name: "Jump to latest", exact: true })).toBeVisible({ timeout: 10_000 });
      soft("follow-resume", viewport.width, theme, "scrolling away from the newest line offers Jump", true, "count");
      await saveCapture(page, "kubernetes-live-follow", viewport.width, theme, "scrolled-up");

      await output.hover();
      await page.mouse.wheel(0, 60000);
      await expect(logs.getByRole("button", { name: "Jump to latest", exact: true })).toHaveCount(0, { timeout: 10_000 });
      const gap = await output.evaluate((element) => element.scrollHeight - element.scrollTop - element.clientHeight);
      soft("follow-resume", viewport.width, theme, "scrolling down to the newest line resumes following without a click",
        await logs.getByRole("button", { name: "Jump to latest", exact: true }).count() === 0 && gap <= 48,
        { gap });
      const lastKey = () => output.evaluate((element) => {
        const lines = [...element.querySelectorAll<HTMLElement>("[data-log-key]")];
        return lines.at(-1)?.dataset.logKey ?? "";
      });
      const beforeKey = await lastKey();
      await page.waitForTimeout(2_500);
      const afterKey = await lastKey();
      const settledGap = await output.evaluate((element) => element.scrollHeight - element.scrollTop - element.clientHeight);
      soft("follow-resume", viewport.width, theme, "the resumed read keeps following new lines",
        afterKey !== beforeKey && settledGap <= 48 && await logs.getByRole("button", { name: "Jump to latest", exact: true }).count() === 0,
        { beforeKey, afterKey, settledGap });
      await saveCapture(page, "kubernetes-live-follow", viewport.width, theme, "resumed");
    });
  }
}

// ===========================================================================
// A rollout removes the selected container; the select moves to one that
// still exists and the read follows it.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Rollout container fallback ${viewport.width} ${theme}`, async ({ browser, request }) => {
      test.setTimeout(180_000);
      if (!controlURL) throw new Error("E2E_LIVE_LOGS_CONTROL_URL is required for the rollout fixture");
      const ready = await request.post(`${controlURL}/rollout/two`, { timeout: 30_000 });
      expect(ready.ok(), `rollout/two HTTP ${ready.status()}`).toBe(true);
      const page = await newPage(browser, viewport, theme);
      const streams = sseRequests(page);
      await openKubernetes(page, "resources");
      await openWorkloadLogs(page, "rollout-app");
      const workload = workloadLogs(page);
      await waitStatus(page, "Live");
      const select = workload.locator('select[aria-label="Log container"]');
      await expect.poll(async () => select.locator("option").evaluateAll((options) => options.map((option) => (option as HTMLOptionElement).value)), { timeout: 30_000 })
        .toContain("metrics-sidecar");
      await page.waitForTimeout(500);

      await select.selectOption("metrics-sidecar");
      await expect(logOutput(page)).toContainText("metrics-sidecar", { timeout: 20_000 });
      soft("rollout-fallback", viewport.width, theme, "the selected container is the one being read",
        streams.some((entry) => /container=metrics-sidecar/.test(entry.url)), streams.slice(-2).map((entry) => entry.url.slice(-120)));
      await saveCapture(page, "kubernetes-live-rollout", viewport.width, theme, "selected-sidecar");

      const breakAt = Date.now();
      const removed = await request.post(`${controlURL}/rollout/one`, { timeout: 30_000 });
      expect(removed.ok(), `rollout/one HTTP ${removed.status()}`).toBe(true);
      await expect.poll(async () => select.inputValue(), { timeout: 30_000 }).not.toBe("metrics-sidecar");
      const selected = await select.inputValue();
      const options = await select.locator("option").evaluateAll((items) => items.map((item) => (item as HTMLOptionElement).value));
      soft("rollout-fallback", viewport.width, theme, "the select moves to a container that still exists",
        options.includes(selected) && selected !== "metrics-sidecar", { selected, options });
      await expect.poll(() => streams.some((entry) => entry.at >= breakAt && !/container=metrics-sidecar/.test(entry.url)), { timeout: 20_000 }).toBe(true);
      soft("rollout-fallback", viewport.width, theme, "the live read follows the container that remains",
        streams.some((entry) => entry.at >= breakAt && !/container=metrics-sidecar/.test(entry.url)) && (await statusText(page)) === "Live",
        streams.filter((entry) => entry.at >= breakAt).slice(-2).map((entry) => entry.url.slice(-140)));
      await saveCapture(page, "kubernetes-live-rollout", viewport.width, theme, "fallback-container");
    });
  }
}

// ===========================================================================
// A safety-limit-stopped compact read can start a new read from the card.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Compact limited reload ${viewport.width} ${theme}`, async ({ browser }) => {
      test.setTimeout(120_000);
      const page = await newPage(browser, viewport, theme, { "limit-pod": "limit" });
      const fixtureStreams = () => page.evaluate(() => (window as Window & { __liveLogsFixtureStreams?: number }).__liveLogsFixtureStreams ?? 0);
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "limit-pod");
      await openDrawerTab(page, "overview", "Overview");
      const compact = compactLogSlot(page).locator('.resource-log-viewer[data-compact="true"]');
      await expect(compact).toBeVisible({ timeout: 20_000 });
      await expect.poll(async () => (await compact.locator(".log-status").innerText()).trim(), { timeout: 20_000 }).toBe("Stopped");
      const reload = compact.getByRole("button", { name: "Reload logs", exact: true });
      await expect(reload).toBeVisible();
      soft("compact-reload", viewport.width, theme, "a limited compact read offers Reload in the card", await reload.isVisible(), "reload");
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "limited");
      const before = await fixtureStreams();
      await reload.click();
      await expect.poll(fixtureStreams, { timeout: 20_000 }).toBeGreaterThan(before);
      soft("compact-reload", viewport.width, theme, "Reload starts a new read", (await fixtureStreams()) > before, { before, after: await fixtureStreams() });
      await expect.poll(async () => (await compact.locator(".log-status").innerText()).trim(), { timeout: 20_000 }).toBe("Stopped");
      await saveCapture(page, "kubernetes-live-compact", viewport.width, theme, "limited-reloaded");
    });
  }
}

// ===========================================================================
// No dot separator anywhere, including the events and crashes counts.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`No dot separator ${viewport.width} ${theme}`, async ({ browser }) => {
      test.setTimeout(120_000);
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "nodes");
      await openPodLogs(page, longPod);
      const scans: Array<{ surface: string; text: string }> = [];
      const scan = async (surface: string) => scans.push({ surface, text: await drawer(page).innerText() });
      await scan("logs");
      await openDrawerTab(page, "events", "Events");
      await expect(drawer(page).locator('section[aria-label="Events of this resource"]')).toBeVisible({ timeout: 20_000 });
      await scan("events");
      await saveCapture(page, "kubernetes-live-no-dot", viewport.width, theme, "events");
      await openDrawerTab(page, "timeline", "Timeline");
      await expect(drawer(page).locator('section[aria-label="Resource change history"]')).toBeVisible({ timeout: 30_000 });
      await page.waitForTimeout(800);
      await scan("timeline");
      await saveCapture(page, "kubernetes-live-no-dot", viewport.width, theme, "timeline");
      await openDrawerTab(page, "overview", "Overview");
      await scan("overview");
      const dotted = scans.filter((entry) => /[·•]/.test(entry.text)).map((entry) => entry.surface);
      soft("no-dot-separator", viewport.width, theme, "no dot separator in logs, events, timeline or overview", dotted.length === 0, dotted);
      const timelineText = (scans.find((entry) => entry.surface === "timeline")?.text ?? "").replace(/\s+/g, " ");
      const countLine = timelineText.match(/(\d+)\s+events?\s+and\s+(\d+)\s+crash(?:es)?/);
      soft("no-dot-separator", viewport.width, theme, "the events and crashes count is separated by words",
        Boolean(countLine) || !/\d+\s*[·•]\s*\d+/.test(timelineText), { countLine: countLine?.[0] ?? null, sample: timelineText.slice(0, 240) });
    });
  }
}

// ===========================================================================
// Earlier log checks that still hold on the current markup.
// ===========================================================================
for (const viewport of [viewports[0], viewports[2]] as const) {
  for (const theme of themes) {
    test(`Logs first paint ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme, { "quiet-pod": "quiet" });
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "quiet-pod");
      const logs = podLogs(page);
      await expect(logs.getByText("Waiting for the first log line…", { exact: true })).toBeVisible({ timeout: 8_000 });
      await waitStatus(page, "Live");
      const waitingText = await logs.innerText();
      soft("first-paint-waiting", viewport.width, theme, "first paint says waiting", waitingText.includes("Waiting for the first log line…"), waitingText.slice(0, 200));
      soft("first-paint-waiting", viewport.width, theme, "never says selected time", !waitingText.includes("No log lines in the selected time"), waitingText.slice(0, 200));
      soft("quiet-and-ended", viewport.width, theme, "quiet sentence absent before the heartbeat window", !waitingText.includes("Waiting for new log lines."), waitingText.slice(0, 200));
      await saveCapture(page, "kubernetes-live-logs-first-paint", viewport.width, theme, "waiting");
      await expect(logs.getByText("Waiting for new log lines.", { exact: true })).toBeVisible({ timeout: 15_000 });
      soft("quiet-and-ended", viewport.width, theme, "quiet sentence on a live heartbeat-only read", (await statusText(page)) === "Live", await statusText(page));
      await saveCapture(page, "kubernetes-live-logs-first-paint", viewport.width, theme, "quiet");
    });

    test(`Logs ended and stopped ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme, { "ended-pod": "ended", "limit-pod": "limit" });
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "ended-pod");
      await waitStatus(page, "Ended");
      const endedOutput = await logOutput(page).innerText();
      soft("quiet-and-ended", viewport.width, theme, "ended empty state uses ended wording", /ended/i.test(endedOutput) && /No further lines will arrive/i.test(endedOutput), endedOutput.slice(0, 240));
      soft("quiet-and-ended", viewport.width, theme, "ended empty state is not the quiet sentence", !/container is quiet/i.test(endedOutput), endedOutput.slice(0, 240));
      soft("ended-and-stopped", viewport.width, theme, "ended Pod has no Follow", await drawer(page).getByRole("button", { name: "Follow", exact: true }).count() === 0, await statusText(page));
      soft("ended-and-stopped", viewport.width, theme, "ended Pod is not Unavailable", (await statusText(page)) !== "Unavailable", await statusText(page));
      await saveCapture(page, "kubernetes-live-logs-ended", viewport.width, theme, "ended");
      await closeDrawer(page);

      await openPodLogs(page, "limit-pod");
      await waitStatus(page, "Stopped");
      soft("ended-and-stopped", viewport.width, theme, "limit-stopped reads Stopped", (await statusText(page)) === "Stopped", await statusText(page));
      soft("ended-and-stopped", viewport.width, theme, "limit-stopped is not Ended", (await statusText(page)) !== "Ended", await statusText(page));
      soft("ended-and-stopped", viewport.width, theme, "limit-stopped has no Follow", await drawer(page).getByRole("button", { name: "Follow", exact: true }).count() === 0, await statusText(page));
      await saveCapture(page, "kubernetes-live-logs-ended", viewport.width, theme, "stopped");
    });

    test(`Logs live dot and jump ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme, { "scroll-pod": "bulk" });
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "checkout-api-0");
      const logs = podLogs(page);
      await waitStatus(page, "Live");
      const dot = logs.locator('.log-status[data-log-status="is-live"] .log-dot');
      await expect(dot).toBeVisible();
      const moving = await dot.evaluate((element) => {
        const style = getComputedStyle(element);
        return { name: style.animationName, duration: style.animationDuration };
      });
      soft("live-dot-and-jump", viewport.width, theme, "Live dot animates", moving.name === "log-dot-pulse", moving);
      await saveCapture(page, "kubernetes-live-logs-live-dot", viewport.width, theme, "animated");
      await page.emulateMedia({ reducedMotion: "reduce", colorScheme: theme });
      const still = await dot.evaluate((element) => {
        const style = getComputedStyle(element);
        return { name: style.animationName, duration: style.animationDuration };
      });
      soft("live-dot-and-jump", viewport.width, theme, "reduced motion stops the dot", still.name === "none", still);
      await saveCapture(page, "kubernetes-live-logs-live-dot", viewport.width, theme, "reduced-motion");
      await page.emulateMedia({ reducedMotion: "no-preference", colorScheme: theme });
      soft("live-dot-and-jump", viewport.width, theme, "no retained/evicted stats", !/\bretained\b|\bevicted\b/i.test(await fullLogSlot(page).innerText()), "stats");
      await closeDrawer(page);

      await openPodLogs(page, "scroll-pod");
      const scrolling = podLogs(page);
      const output = logOutput(page);
      await expect.poll(async () => output.locator("[data-log-key]").count(), { timeout: 15_000 }).toBeGreaterThanOrEqual(300);
      soft("live-dot-and-jump", viewport.width, theme, "Jump absent at bottom", await scrolling.getByRole("button", { name: "Jump to latest", exact: true }).count() === 0, "count");
      await output.evaluate((element) => { element.scrollTop = 0; element.dispatchEvent(new Event("scroll", { bubbles: true })); });
      await expect(scrolling.getByRole("button", { name: "Jump to latest", exact: true })).toBeVisible({ timeout: 5_000 });
      await scrolling.locator('summary[aria-label="More log actions"]').click();
      const menuLatest = scrolling.getByRole("button", { name: "Scroll to latest", exact: true });
      soft("live-dot-and-jump", viewport.width, theme, "menu Scroll to latest appears when scrolled up", await menuLatest.count() === 1, "count");
      await saveCapture(page, "kubernetes-live-logs-jump", viewport.width, theme, "scrolled-up");
      await scrolling.getByRole("button", { name: "Jump to latest", exact: true }).click();
      await expect(scrolling.getByRole("button", { name: "Jump to latest", exact: true })).toHaveCount(0, { timeout: 5_000 });
      soft("live-dot-and-jump", viewport.width, theme, "menu Scroll to latest gone at bottom", await scrolling.getByRole("button", { name: "Scroll to latest", exact: true }).count() === 0, "count");
      await saveCapture(page, "kubernetes-live-logs-jump", viewport.width, theme, "at-bottom");
    });

    test(`Row logs under 300ms ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "resources");
      let describeStarted = false;
      let describeFinished = false;
      await page.route((url) => url.pathname.endsWith("/describe"), async (route) => {
        describeStarted = true;
        await new Promise((resolve) => setTimeout(resolve, 5_000));
        describeFinished = true;
        await route.continue().catch(() => {});
      });
      const search = page.getByRole("textbox", { name: "Resource name", exact: true });
      await search.fill("checkout-api");
      const row = page.locator('[role="listitem"]').filter({ hasText: "checkout-api" }).first();
      await expect(row).toBeVisible({ timeout: 30_000 });
      const startedAt = Date.now();
      await row.getByRole("button", { name: "Logs for checkout-api", exact: true }).click();
      await expect(fullLogSlot(page)).toBeVisible({ timeout: 5_000 });
      const elapsed = Date.now() - startedAt;
      soft("logs-first-paint", viewport.width, theme, "Logs tab paints under 300ms", elapsed < 300, { elapsed, describeStarted, describeFinished });
      soft("logs-first-paint", viewport.width, theme, "Logs paint before describe resolves", !describeFinished, { elapsed, describeStarted, describeFinished });
      await expect(page.locator("[data-resource-preparing]")).toBeVisible({ timeout: 3_000 });
      const preparing = await page.locator("[data-resource-preparing]").innerText();
      soft("logs-first-paint", viewport.width, theme, "Preparing names the resource", preparing.includes("checkout-api"), preparing.slice(0, 200));
      soft("logs-first-paint", viewport.width, theme, "Preparing names the kind", preparing.includes("Deployment"), preparing.slice(0, 200));
      soft("logs-first-paint", viewport.width, theme, "Preparing is not a bare skeleton", await drawer(page).locator(".sk").count() === 0, "skeletons");
      await saveCapture(page, "kubernetes-live-detail-preparing", viewport.width, theme, "logs-open");
      await expect.poll(() => describeFinished, { timeout: 15_000 }).toBe(true);
      await expect(page.locator("[data-resource-preparing]")).toHaveCount(0, { timeout: 10_000 });
      await closeDrawer(page);

      await selectView(page, "Workloads");
      for (const [name, kind] of [["settlement", "Job"], ["edge-agent", "DaemonSet"]] as const) {
        await search.fill(name);
        const kindRow = page.locator('[role="listitem"]').filter({ hasText: name }).first();
        await expect(kindRow).toBeVisible({ timeout: 20_000 });
        const actions = await kindRow.locator('[data-row-action="logs"]').count();
        soft("logs-first-paint", viewport.width, theme, `${kind} row has no Logs action`, actions === 0, actions);
      }
      await search.fill(bulkDeployment);
      const streamable = page.locator('[role="listitem"]').filter({ hasText: bulkDeployment }).first();
      await expect(streamable).toBeVisible({ timeout: 20_000 });
      soft("logs-first-paint", viewport.width, theme, "Deployment row has a Logs action", await streamable.locator('[data-row-action="logs"]').count() === 1, "count");
      await saveCapture(page, "kubernetes-live-workloads-actions", viewport.width, theme, "non-stream-kinds");
    });

    test(`Zero crashes ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "nodes");
      await openPodLogs(page, "long-container-pod");
      await drawer(page).locator("#kubernetes-drawer-tab-overview").click();
      await expect(drawer(page).locator(".resource-overview")).toBeVisible({ timeout: 30_000 });
      const panels = await drawer(page).innerText();
      soft("crash-section", viewport.width, theme, "no crash section at zero crashes", !/crashes in the/i.test(panels), panels.slice(0, 200));
      soft("crash-section", viewport.width, theme, "no crash pager on a single page", await drawer(page).getByRole("navigation", { name: "Crash pages", exact: true }).count() === 0, "count");
      await saveCapture(page, "kubernetes-live-detail-crashes", viewport.width, theme, "zero");
    });

    test(`Issue subject ${viewport.width} ${theme}`, async ({ browser }) => {
      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "issues");
      const namespace = page.getByRole("combobox", { name: "Issue namespace", exact: true });
      await namespace.click();
      await namespace.fill("payments");
      await page.keyboard.press("Enter");
      await expect(namespace).toHaveValue("payments");
      const subject = page.locator("[data-issue-subject]").filter({ hasText: longPod }).first();
      await expect(subject).toBeVisible({ timeout: 45_000 });
      const geometry = await subject.evaluate((element) => {
        const style = getComputedStyle(element);
        const rect = element.getBoundingClientRect();
        const lineHeight = parseFloat(style.lineHeight || "0");
        return {
          text: element.textContent, title: element.getAttribute("title"), overflow: style.textOverflow,
          whiteSpace: style.whiteSpace, clientWidth: element.clientWidth, scrollWidth: element.scrollWidth,
          height: rect.height, lineHeight, right: rect.right, viewport: window.innerWidth,
          docOverflow: document.documentElement.scrollWidth - window.innerWidth,
        };
      });
      soft("issue-subject", viewport.width, theme, "subject shows the full name in title", geometry.title === `payments/${longPod}`, geometry.title);
      soft("issue-subject", viewport.width, theme, "subject is one nowrap ellipsis line", geometry.overflow === "ellipsis" && geometry.whiteSpace === "nowrap" && geometry.height <= Math.max(geometry.lineHeight * 1.6, 20), geometry);
      if (viewport.width === 390) {
        soft("issue-subject", viewport.width, theme, "subject is clipped, not wrapped mid-word", geometry.scrollWidth > geometry.clientWidth, { clientWidth: geometry.clientWidth, scrollWidth: geometry.scrollWidth });
      }
      soft("issue-subject", viewport.width, theme, "subject stays inside the viewport", geometry.right <= geometry.viewport + 1 && geometry.docOverflow <= 1, { right: geometry.right, viewport: geometry.viewport, docOverflow: geometry.docOverflow });
      await saveCapture(page, "kubernetes-live-issues-subject", viewport.width, theme, "long-subject");
    });
  }
}

for (const width of [1440, 390] as const) {
  test(`Workloads pager ${width} light`, async ({ browser }) => {
    const viewport = viewports.find((item) => item.width === width)!;
    const theme: Theme = "light";
    const page = await newPage(browser, viewport, theme);
    await openKubernetes(page, "resources");
    await selectView(page, "Workloads");
    const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
    await expect.poll(async () => rows.count(), { timeout: 45_000 }).toBeGreaterThan(1);
    const pager = page.getByRole("navigation", { name: "Page navigation", exact: true });
    await expect(pager).toBeVisible({ timeout: 10_000 });
    const next = page.getByRole("button", { name: "Next page", exact: true });
    soft("pager", width, theme, "multi-page list keeps a pager", await pager.isVisible(), true);
    soft("pager", width, theme, "multi-page pager can move forward", await next.isEnabled(), await next.isDisabled());
    await saveCapture(page, "kubernetes-live-pager", width, theme, "multi-page");
    await next.click();
    await expect(pager.getByText("Page 2", { exact: true })).toBeVisible({ timeout: 20_000 });
    soft("pager", width, theme, "second page renders", (await rows.count()) > 0, await rows.count());
    await pager.getByRole("button", { name: "Prev page", exact: true }).click();
    await expect(pager.getByText("Page 1", { exact: true })).toBeVisible({ timeout: 20_000 });

    const search = page.getByRole("textbox", { name: "Resource name", exact: true });
    await search.fill("bulk-app");
    await expect.poll(async () => rows.count(), { timeout: 30_000 }).toBeGreaterThan(0);
    await expect.poll(async () => pager.count(), { timeout: 30_000 }).toBe(0);
    soft("pager", width, theme, "single-page Workloads list has no pager", await pager.count() === 0, { rows: await rows.count() });
    await saveCapture(page, "kubernetes-live-pager", width, theme, "single-page");
  });
}

// ===========================================================================
// The real revoked-credential path. No /sync route fixture: fakekube
// revokes the token at the API server (every call answers 401) while the token
// file stays readable, so the connector still resolves and the server itself
// answers 200 with state=error and the durable first_ready_at. Declared last.
// ===========================================================================
for (const viewport of viewports) {
  for (const theme of themes) {
    test(`Revoked credential ${viewport.width} ${theme}`, async ({ browser, request }) => {
      test.setTimeout(300_000);
      if (!controlURL) throw new Error("E2E_LIVE_LOGS_CONTROL_URL is required for the credential proof");
      const baseURL = process.env.E2E_BASE_URL || "http://127.0.0.1:8080";
      const headers = { "X-Gateway-Secret": process.env.E2E_GATEWAY_SECRET ?? "" };
      const syncURL = `${baseURL}/api/admin/kubernetes/sync?cluster=${encodeURIComponent(cluster)}`;

      // Restore the credential file and wait for the next healthy cycle, so
      // every rectangle starts from a published cluster.
      const restored = await request.post(`${controlURL}/restore-credential`, { timeout: 60_000 });
      expect(restored.ok(), `restore-credential HTTP ${restored.status()}`).toBe(true);
      await expect.poll(async () => (await request.get(`${controlURL}/sync`, { timeout: 20_000 })).json().then((body) => body.state), { timeout: 120_000 }).toBe("ready");
      const before = await realSyncReport(request);
      expect(before.first_ready_at, "the cluster must have published once").toBeTruthy();

      const page = await newPage(browser, viewport, theme);
      await openKubernetes(page, "resources");
      await selectView(page, "Workloads");
      const rows = page.getByRole("region", { name: "Workloads", exact: true }).locator('[role="listitem"]');
      await expect.poll(async () => rows.count(), { timeout: 60_000 }).toBeGreaterThan(5);
      await saveCapture(page, "kubernetes-live-credential", viewport.width, theme, "before-break");

      const broken = await request.post(`${controlURL}/break-credential`, { timeout: 30_000 });
      expect(broken.ok(), `break-credential HTTP ${broken.status()}`).toBe(true);
      // The server's own report after the credential is gone. This is the
      // durable answer the UI must render, not a route fixture.
      await expect.poll(async () => (await request.get(syncURL, { headers, timeout: 20_000 })).json().then((body) => body.state), { timeout: 60_000 }).toBe("error");
      const liveSync = await request.get(syncURL, { headers, timeout: 30_000 });
      const liveBody = await liveSync.json() as { state?: string; first_ready_at?: string };
      soft("revoked-credential", viewport.width, theme, "the server answers 200 with state error and first_ready_at",
        liveSync.status() === 200 && liveBody.state === "error" && liveBody.first_ready_at === before.first_ready_at,
        { status: liveSync.status(), state: liveBody.state, first_ready_at: liveBody.first_ready_at, before: before.first_ready_at });

      // Wait until the stored snapshot is old enough to be a real measurement:
      // the strip only labels an age it can stand behind, and a value under five
      // seconds is deliberately left unsaid.
      await expect.poll(async () => (await request.get(syncURL, { headers, timeout: 20_000 })).json().then((body) => body.age_s), { timeout: 60_000 }).toBeGreaterThanOrEqual(6);

      // The live page asks the server again through its own Refresh control.
      await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
      await page.waitForTimeout(1_500);
      const strip = page.locator('[data-sync-strip="failed"]');
      const indicator = page.locator('[data-sync-state="failed"]');
      const stripVisible = await strip.isVisible().catch(() => false);
      const indicatorVisible = await indicator.isVisible().catch(() => false);
      const indicatorText = indicatorVisible ? (await indicator.innerText()).trim() : "";
      const dotClass = indicatorVisible ? (await indicator.locator('[aria-hidden="true"]').getAttribute("class") ?? "") : "";
      soft("revoked-credential", viewport.width, theme, "the sync indicator says Failed and is not green",
        indicatorVisible && indicatorText === "Failed" && /bg-sev-critical/.test(dotClass) && !/bg-sev-ok/.test(dotClass),
        { indicatorVisible, indicatorText, dotClass });
      const stripText = stripVisible ? (await strip.innerText()).replace(/\s+/g, " ") : "";
      soft("revoked-credential", viewport.width, theme, "the strip names the failure", stripVisible && stripText.includes("Cluster sync failed"), { stripVisible, stripText: stripText.slice(0, 220) });
      soft("revoked-credential", viewport.width, theme, "the data stays on screen", (await rows.count()) > 5, await rows.count());
      const retry = strip.getByRole("button", { name: "Retry sync", exact: true });
      soft("failure-age-and-setup", viewport.width, theme, "the failed strip carries Retry",
        (await retry.count()) === 1 && await retry.isVisible() && await retry.isEnabled(),
        { count: await retry.count() });
      const ageNode = strip.locator("[data-sync-age]");
      const ageText = (await ageNode.count()) ? (await ageNode.innerText()).trim() : "";
      soft("failure-age-and-setup", viewport.width, theme, "the data kept on screen carries a real age",
        /^Showing data from \d+ (second|seconds|minute|minutes|hour|hours) ago\.$/.test(ageText), ageText);
      soft("failure-age-and-setup", viewport.width, theme, "the strip never calls the retained data just now",
        !/just now|loaded just now|0 seconds ago/i.test(stripText), stripText.slice(0, 220));
      const liveCard = page.locator("article[aria-labelledby='kubernetes-connector-title']");
      soft("revoked-credential", viewport.width, theme, "the live page does not replace the cluster with a connector-missing card",
        (await liveCard.count()) === 0, { connectorCard: (await liveCard.count()) > 0 ? (await liveCard.innerText()).replace(/\s+/g, " ").slice(0, 200) : null });
      soft("revoked-credential", viewport.width, theme, "Preparing does not reappear after the failure",
        (await page.locator("[data-sync-health]").count()) === 0 && !(await page.locator("body").innerText()).includes("Preparing the cluster"),
        "preparing");
      await saveCapture(page, "kubernetes-live-credential", viewport.width, theme, "live-error");

      // Cold reload: the same failure must be named on a non-Overview view.
      await page.reload();
      await page.waitForLoadState("domcontentloaded");
      await page.waitForTimeout(5_000);
      const tabs = page.getByRole("tablist", { name: "Kubernetes views", exact: true });
      const tabsVisible = await tabs.isVisible().catch(() => false);
      if (tabsVisible) {
        const workloadsTab = viewTab(page, "Workloads");
        if (await workloadsTab.isVisible().catch(() => false)) {
          await workloadsTab.click();
          await expect(page.locator("#kubernetes-view-panel")).toBeVisible({ timeout: 20_000 });
          await page.waitForTimeout(2_000);
        }
      }
      const coldStrip = page.locator('[data-sync-strip="failed"]');
      const coldStripVisible = await coldStrip.isVisible().catch(() => false);
      const mainText = (await page.locator("main").innerText()).replace(/\s+/g, " ");
      const coldCard = page.locator("article[aria-labelledby='kubernetes-connector-title']");
      const coldCardText = (await coldCard.count()) ? (await coldCard.innerText()).replace(/\s+/g, " ") : "";
      const panelText = (await page.locator("#kubernetes-view-panel").count())
        ? (await page.locator("#kubernetes-view-panel").innerText()).replace(/\s+/g, " ")
        : "";
      soft("revoked-credential", viewport.width, theme, "a cold reload names the failure on a non-Overview view instead of rendering blank",
        tabsVisible && coldStripVisible && (panelText.includes("Cluster sync failed") || mainText.includes("Cluster sync failed")),
        { tabsVisible, coldStripVisible, main: mainText.slice(0, 260) });
      soft("revoked-credential", viewport.width, theme, "a cold reload does not replace the sync failure with a connector-missing card",
        (await coldCard.count()) === 0, { connectorCard: coldCardText.slice(0, 200) });
      soft("revoked-credential", viewport.width, theme, "a cold reload does not bring Preparing back",
        (await page.locator("[data-sync-health]").count()) === 0 && !mainText.includes("Preparing the cluster"),
        "preparing");
      const coldRetry = coldStrip.getByRole("button", { name: "Retry sync", exact: true });
      soft("failure-age-and-setup", viewport.width, theme, "the cold failed strip carries Retry",
        (await coldStrip.locator("[data-sync-retry]").count()) === 1 && await coldRetry.isVisible(),
        { count: await coldStrip.locator("[data-sync-retry]").count() });
      soft("failure-age-and-setup", viewport.width, theme, "a cold reload claims no age for data it does not have",
        (await page.locator("[data-sync-age]").count()) === 0
          && !/Showing data from/i.test(mainText)
          && !/just now|loaded just now|0 seconds ago/i.test(mainText),
        { main: mainText.slice(0, 260) });
      const coldSync = await request.get(syncURL, { headers, timeout: 30_000 });
      const coldBody = await coldSync.json() as { state?: string; first_ready_at?: string };
      soft("revoked-credential", viewport.width, theme, "first_ready_at still arrives on the cold path",
        coldSync.status() === 200 && coldBody.state === "error" && coldBody.first_ready_at === before.first_ready_at,
        { status: coldSync.status(), state: coldBody.state, first_ready_at: coldBody.first_ready_at });
      await saveCapture(page, "kubernetes-live-credential", viewport.width, theme, "cold-reload-error");
    });
  }
}

// ===========================================================================
// The other half of the dead-credential distinction: a deployment that truly has no
// connector must still get the setup card, and a configured cluster whose
// credential never resolved has never published, so it owes no age at all.
// Both are separate real versus processes on their own ports and state dirs,
// started by the harness visual seed. No route fixtures.
// ===========================================================================
for (const width of [1440, 390] as const) {
  for (const theme of themes) {
    test(`Genuine not-configured cluster ${width} ${theme}`, async ({ browser }) => {
      const setupURL = process.env.E2E_LIVE_LOGS_SETUP_URL;
      if (!setupURL) throw new Error("E2E_LIVE_LOGS_SETUP_URL is required for the connector distinction");
      const viewport = viewports.find((item) => item.width === width)!;
      const page = await newPage(browser, viewport, theme);
      await page.goto(`${setupURL}/agent/kubernetes?view=overview`);
      await signInWithGatewaySecret(page);
      const card = page.locator("article[aria-labelledby='kubernetes-connector-title']");
      await expect(card).toBeVisible({ timeout: 60_000 });
      const cardText = (await card.innerText()).replace(/\s+/g, " ");
      soft("failure-age-and-setup", width, theme, "the genuine not-configured cluster shows the setup card",
        /Kubernetes connector/.test(cardText) && /Connect a Kubernetes cluster to see it here\./.test(cardText), cardText.slice(0, 240));
      soft("failure-age-and-setup", width, theme, "setup is not dressed as a sync failure",
        (await page.locator("[data-sync-strip]").count()) === 0 && (await page.locator("[data-sync-health]").count()) === 0,
        { strip: await page.locator("[data-sync-strip]").count(), health: await page.locator("[data-sync-health]").count() });
      soft("failure-age-and-setup", width, theme, "setup shows no view tabs and claims no age",
        (await page.getByRole("tablist", { name: "Kubernetes views", exact: true }).count()) === 0
          && (await page.locator("[data-sync-age]").count()) === 0
          && !/Showing data from/i.test(cardText),
        { tabs: await page.getByRole("tablist", { name: "Kubernetes views", exact: true }).count() });
      await saveCapture(page, "kubernetes-live-connector-distinction", width, theme, "not-configured");
    });

    test(`Never-published cluster with a dead credential ${width} ${theme}`, async ({ browser, request }) => {
      const neverURL = process.env.E2E_LIVE_LOGS_NEVER_PUBLISHED_URL;
      if (!neverURL) throw new Error("E2E_LIVE_LOGS_NEVER_PUBLISHED_URL is required for the age-honesty proof");
      const headers = { "X-Gateway-Secret": process.env.E2E_GATEWAY_SECRET ?? "" };
      const viewport = viewports.find((item) => item.width === width)!;

      // The server's own answer: a failure report for a cluster that never
      // published a snapshot carries no first_ready_at and no age_s.
      const answer = await request.get(`${neverURL}/api/admin/kubernetes/sync?cluster=live-logs-never`, { headers, timeout: 30_000 });
      const report = await answer.json() as { state?: string; first_ready_at?: string; age_s?: number };
      soft("failure-age-and-setup", width, theme, "a never-published cluster's report claims no age",
        answer.status() === 200 && report.state === "error" && report.first_ready_at == null && report.age_s == null,
        { status: answer.status(), state: report.state, first_ready_at: report.first_ready_at ?? null, age_s: report.age_s ?? null });

      const page = await newPage(browser, viewport, theme);
      await page.goto(`${neverURL}/agent/kubernetes?cluster=live-logs-never&view=nodes`);
      await signInWithGatewaySecret(page);
      const surface = page.locator('[data-sync-health="failed"]');
      await expect(surface).toBeVisible({ timeout: 60_000 });
      const mainText = (await page.locator("main").innerText()).replace(/\s+/g, " ");
      soft("failure-age-and-setup", width, theme, "a never-published failure names itself and blocks the views",
        /Cluster sync failed/.test(mainText) && (await page.locator("[data-sync-strip]").count()) === 0,
        { main: mainText.slice(0, 260), strip: await page.locator("[data-sync-strip]").count() });
      soft("failure-age-and-setup", width, theme, "no age is claimed when nothing was ever published",
        (await page.locator("[data-sync-age]").count()) === 0
          && !/Showing data from/i.test(mainText)
          && !/loaded just now|just now|0 seconds ago/i.test(mainText),
        { main: mainText.slice(0, 260), ageNodes: await page.locator("[data-sync-age]").count() });
      soft("failure-age-and-setup", width, theme, "the never-published failure offers the same Retry",
        (await surface.locator("[data-sync-retry]").count()) === 1 && await surface.getByRole("button", { name: "Retry sync", exact: true }).isVisible(),
        { retry: await surface.locator("[data-sync-retry]").count() });
      await saveCapture(page, "kubernetes-live-connector-distinction", width, theme, "never-published");
    });
  }
}

// ===========================================================================
// A caller without infrastructure:view is answered about the
// permission, never about the connector.
//
// The controller now answers the permission before it looks at whether a
// connector exists or whether its credential still resolves, so an unauthorized
// caller gets 403 and learns nothing about the deployment (Go test:
// TestKubernetesPermissionIsAnsweredBeforeConnectorState). This spec
// proves the surface half: when every Kubernetes route answers the controller's
// exact 403, the page renders that refusal and never the setup card, a sync
// failure, view tabs, or an age.
//
// Fixture: the 403 body is the controller's exact refusal word for word. A
// community gateway session always holds infrastructure:view
// (grantCommunityPermissions), so this denial cannot be produced by the seeded
// stack; the server ordering itself is Go-test evidence.
const permissionDenied = { status: 403, error: "infrastructure:view permission is required" };

for (const width of [1440, 390] as const) {
  for (const theme of themes) {
    test(`permission answers before the connector ${width} ${theme}`, async ({ browser }) => {
      const viewport = viewports.find((item) => item.width === width)!;
      const page = await newPage(browser, viewport, theme);
      await page.route(
        (url) => url.pathname === "/api/admin/kubernetes" || url.pathname.startsWith("/api/admin/kubernetes/"),
        async (route) => {
          await route.fulfill({ status: permissionDenied.status, contentType: "application/json", body: JSON.stringify({ error: permissionDenied.error }) });
        },
      );
      await page.goto(`/agent/kubernetes?cluster=${encodeURIComponent(cluster)}&view=overview`);
      await signInWithGatewaySecret(page);

      const alert = page.getByRole("alert").filter({ hasText: "infrastructure:view permission is required" });
      await expect(alert).toBeVisible({ timeout: 60_000 });
      const mainText = (await page.locator("main").innerText()).replace(/\s+/g, " ");
      soft("permission-first", width, theme, "the page names the missing permission",
        /infrastructure:view permission is required/.test(mainText),
        { main: mainText.slice(0, 260) });
      soft("permission-first", width, theme, "the answer is not the connector setup card",
        (await page.locator("article[aria-labelledby='kubernetes-connector-title']").count()) === 0
          && !/Connect a Kubernetes cluster to see it here\./.test(mainText),
        { main: mainText.slice(0, 260) });
      soft("permission-first", width, theme, "the answer carries no connector state or data",
        (await page.getByRole("tablist", { name: "Kubernetes views", exact: true }).count()) === 0
          && (await page.locator("[data-sync-health]").count()) === 0
          && (await page.locator("[data-sync-strip]").count()) === 0
          && (await page.locator("[data-sync-age]").count()) === 0
          && !/Cluster sync failed|Showing data from/i.test(mainText),
        { tabs: await page.getByRole("tablist", { name: "Kubernetes views", exact: true }).count(), main: mainText.slice(0, 260) });
      record("permission-first", width, theme, "evidence class", true, {
        class: "fixture", reason: "403 body is the controller's exact refusal; a community gateway session always holds infrastructure:view",
      });
      await saveCapture(page, "kubernetes-live-permission", width, theme, "denied");
    });
  }
}

// Application-level delta proof; only held sync envelopes and quiet/terminal
// streams are fixtures. Populated logs and same-store restart use the stack.
for (const viewport of [viewports[0], viewports[2]] as const) {
  for (const theme of themes) {
    test(`Preparation continuity delta ${viewport.width} ${theme}`, async ({ browser, request }) => {
      const real = await realSyncReport(request);
      const baseURL = process.env.E2E_BASE_URL!;
      const response = await request.get(`${baseURL}/api/admin/kubernetes/overview?cluster=${cluster}`, { headers: { "X-Gateway-Secret": process.env.E2E_GATEWAY_SECRET ?? "" } });
      expect(response.ok()).toBe(true);
      const overview = await response.json();
      const remaining = ["ControllerRevision", "Ingress", "PersistentVolumeClaim", "ConfigMap", "Secret", "ServiceAccount", "HTTPRoute", "Gateway"];
      const progress = {
        step: "listing", step_index: 2, step_total: 4, steps_done: ["connected"],
        counts: { Pod: 12, Deployment: 4, Namespace: 3, DaemonSet: 0 },
        kinds_done: 8, kinds_total: 20, cluster_version: "v1.31.0", node_count: 2,
        started_at: minutesAgo(1), updated_at: new Date().toISOString(),
        remaining_kinds: ["Service", "ReplicaSet", "CronJob", "HorizontalPodAutoscaler", ...remaining],
        kind_status: Object.fromEntries(["Service", "ReplicaSet", "CronJob", "HorizontalPodAutoscaler", ...remaining].map((kind) => [kind, "pending"])), 
      };
      let publishedCore = false;
      const forced: { report?: SyncReport } = { report: { ...real, state: "syncing", first_ready_at: undefined, age_s: 0, pending_kinds: 12, ready_kinds: 8, total_kinds: 20, failing_kinds: 0, failing: [], kinds: {}, progress } };
      const page = await newPage(browser, viewport, theme);
      await syncRoute(page, forced);
      const overviewRouteMatch = (url: URL) => url.pathname.endsWith("/api/admin/kubernetes/overview");
      await page.route(overviewRouteMatch, (route) => route.fulfill({ json: { ...overview, sync: publishedCore ? { state: "ready", age_s: 0, partial: false } : { state: "syncing", age_s: 0, partial: false, progress } } }));
      await openKubernetes(page);
      const panel = page.locator("[data-preparing-panel]");
      const bar = panel.getByRole("progressbar");
      await expect(bar).toHaveAttribute("aria-valuenow", "8");
      const assertProgress = async (done: number) => {
        await expect(panel).toBeVisible();
        await expect(panel.locator("[data-step]")).toHaveCount(4);
        await expect(bar).toHaveCount(1);
        await expect(bar).toHaveAttribute("aria-valuenow", String(done));
        await expect(bar).toHaveAttribute("aria-valuemax", "20");
        await expect(panel.locator('[data-state="unknown"]')).toHaveCount(0);
        await expect(panel).not.toContainText(/unknown|Synced|\d+\s*%|ETA/i);
        await expect(panel.locator("[data-first-sync-counts]")).toHaveAttribute("aria-label", "Pods 12, Deployments 4, Namespaces 3, DaemonSets 0");
        await expect(panel.locator('[data-step="connected"]')).toHaveAttribute("data-state", "done");
        for (const step of ["building", "metrics"]) await expect(panel.locator(`[data-step="${step}"]`)).toHaveAttribute("data-state", "waiting");
        const geometry = await panel.evaluate((element) => ({
          rowsBottom: Math.max(...Array.from(element.querySelectorAll("[data-step]")).map((row) => row.getBoundingClientRect().bottom)),
          barTop: element.querySelector('[role="progressbar"]')!.getBoundingClientRect().top,
          overflow: element.scrollWidth > element.clientWidth,
        }));
        expect(geometry.barTop).toBeGreaterThanOrEqual(geometry.rowsBottom);
        expect(geometry.overflow).toBe(false);
        record("preparation-delta", viewport.width, theme, "fixture worker progress", true, { done, geometry, counts: progress.counts });
      };
      await assertProgress(8);
      await saveCapture(page, "prepare-delta", viewport.width, theme, "listing-fixture");
      publishedCore = true;
      progress.kinds_done = 12;
      progress.remaining_kinds = remaining;
      forced.report = { ...forced.report!, progress, pending_kinds: 8, ready_kinds: 12 };
      await page.reload();
      await assertProgress(12);
      await expect(panel).toContainText("Remaining: ControllerRevision (pending)");
      await saveCapture(page, "prepare-delta", viewport.width, theme, "core-published-eight-pending-fixture");
      progress.kinds_done = 13;
      progress.remaining_kinds = remaining.slice(1);
      forced.report = { ...forced.report!, progress, pending_kinds: 7, ready_kinds: 13 };
      await page.getByRole("button", { name: "Refresh Kubernetes data", exact: true }).click();
      await expect(bar).toHaveAttribute("aria-valuenow", "13", { timeout: 30_000 });
      await assertProgress(13);
      await saveCapture(page, "prepare-delta", viewport.width, theme, "advancing-without-reset-fixture");

      // Return to the actual already-ready cluster; watch transient gates too.
      forced.report = undefined;
      await page.unroute(overviewRouteMatch);
      await watchPreparationFlashes(page);
      await page.reload();
      await expect(page.locator("[data-sync-state]")).toHaveAttribute("data-sync-state", "ready", { timeout: 60_000 });
      await expect(panel).toHaveCount(0);
      const restart = await page.request.post(`${controlURL}/restart`, { timeout: 120_000 });
      expect(restart.ok()).toBe(true);
      expect((await restart.json()).first_ready_at).toBe(real.first_ready_at);
      await page.reload();
      await expect(page.locator("[data-sync-state]")).toHaveAttribute("data-sync-state", "ready", { timeout: 60_000 });
      expect(await page.evaluate(() => sessionStorage.getItem("unexpected-preparation"))).toBeNull();
      await expect(panel).toHaveCount(0);
      await expect(page.locator("body")).toContainText(/Updated \d+ s ago/);
      await expect(page.locator("body")).not.toContainText(/Synced \d+s/);
      await saveCapture(page, "prepare-delta", viewport.width, theme, "same-store-restart-live");
      forced.report = forcedReport(real, "syncing");
      await page.reload();
      await expect(page.locator("[data-sync-state]")).toHaveText("Syncing");
      await expect(page.locator("[data-preparing-panel], [data-sync-strip]")).toHaveCount(0);
      await saveCapture(page, "prepare-delta", viewport.width, theme, "routine-topbar-only-fixture");
      forced.report = forcedReport(real, "error");
      await page.reload();
      await expect(page.locator('[data-sync-strip="failed"]')).toBeVisible();
      await expect(page.locator("[data-preparing-panel]")).toHaveCount(0);
      await expect(page.locator('[data-sync-strip="failed"]')).toContainText("Cluster sync failed");
      await saveCapture(page, "prepare-delta", viewport.width, theme, "error-visible-fixture");
    });

    test(`Overview log card application delta ${viewport.width} ${theme}`, async ({ browser }) => {
      for (const subject of ["pod", "deployment"] as const) {
        for (const state of ["waiting", "quiet", "populated", "error", "ended"] as const) {
          const key = subject === "pod" ? "quiet-pod" : bulkDeployment;
          const fixtures: Record<string, SseMode> = state === "populated" ? {} : { [key]: state === "waiting" || state === "quiet" ? "quiet" : state };
          const page = await newPage(browser, viewport, theme, fixtures);
          await openKubernetes(page, "nodes");
          if (subject === "pod") await openPodLogs(page, key); else await openWorkloadLogs(page, key);
          await openDrawerTab(page, "overview", "Overview");
          const card = compactLogSlot(page).locator('.resource-log-viewer[data-compact="true"]');
          await expect(card).toBeVisible();
          if (state === "waiting") await expect(card).toContainText("Waiting for the first log line…");
          if (state === "quiet") await expect(card).toContainText("Waiting for new log lines.", { timeout: 20_000 });
          if (state === "populated") await expect.poll(() => card.locator("[data-log-lines] > span").count(), { timeout: 20_000 }).toBeGreaterThan(0);
          if (state === "error") await expect(card.locator(".log-status")).toHaveText("Unavailable");
          if (state === "ended") await expect(card.locator(".log-status")).toHaveText("Ended");
          const factsToggle = drawer(page).getByRole("button", { name: /Details and conditions/ });
          if (await factsToggle.isVisible() && await factsToggle.getAttribute("aria-expanded") === "false") await factsToggle.click();
          await expect(drawer(page).locator(".resource-facts")).toBeVisible();
          await card.scrollIntoViewIfNeeded();
          const geometry = await card.evaluate((element) => {
            const rect = (node: Element) => { const box = node.getBoundingClientRect(); return { left: box.left, right: box.right, width: box.width }; };
            const panel = element.closest(".resource-tabpanel")!;
            return { card: rect(element), slot: rect(element.parentElement!), panel: rect(panel), facts: rect(panel.querySelector(".resource-facts")!), overflow: panel.scrollWidth > panel.clientWidth };
          });
          record("overview-delta", viewport.width, theme, `${subject} ${state} edges`, true, geometry);
          for (const reference of [geometry.slot, geometry.panel, geometry.facts]) {
            expect(Math.abs(geometry.card.left - reference.left)).toBeLessThan(2);
            expect(Math.abs(geometry.card.right - reference.right)).toBeLessThan(2);
          }
          expect(geometry.overflow).toBe(false);
          const qualification = state === "populated" ? "live" : "fixture";
          await saveCapture(page, `overview-${subject}-delta`, viewport.width, theme, `${state}-${qualification}`);
          if (state === "populated") {
            const openFull = card.getByRole("button", { name: /Open full logs/ });
            await openFull.focus();
            await expect(openFull).toBeFocused();
            await page.keyboard.press("Enter");
            await expect(fullLogSlot(page)).toBeVisible();
            await expect(fullLogSlot(page).locator('.resource-log-viewer[data-compact="false"]')).toBeVisible();
            await expect(fullLogSlot(page).getByRole("combobox", { name: "Log container", exact: true })).toBeVisible();
            const fullBounds = await fullLogSlot(page).evaluate((slot) => {
              const card = slot.querySelector(".resource-log-viewer")!.getBoundingClientRect();
              const parent = slot.getBoundingClientRect();
              const footer = slot.querySelector(".log-footer")!.getBoundingClientRect();
              return { leftDelta: card.left - parent.left, rightDelta: card.right - parent.right, footerOverflow: footer.bottom - card.bottom, overflow: slot.scrollWidth > slot.clientWidth };
            });
            expect(Math.abs(fullBounds.leftDelta)).toBeLessThan(2);
            expect(Math.abs(fullBounds.rightDelta)).toBeLessThan(2);
            expect(fullBounds.footerOverflow).toBeLessThanOrEqual(1);
            expect(fullBounds.overflow).toBe(false);
            record("overview-delta", viewport.width, theme, `${subject} full Logs unaffected`, true, fullBounds);
            await saveCapture(page, `full-${subject}-delta`, viewport.width, theme, "populated-live");
          }
          await page.context().close();
          openContexts.splice(openContexts.indexOf(page.context()), 1);
        }
      }
    });
  }
}

// Isolated layout proof: no app request, login, stream, or runtime mutation.
test("isolated compact log slot fills its available width in every output state", async ({ page }) => {
 const css = fs.readFileSync(path.resolve("src/pages/KubernetesResourceDetail.css"), "utf8");
 for (const width of [1440, 1024, 390]) {
  await page.setViewportSize({ width, height: 900 });
  for (const state of ["waiting", "quiet", "populated", "ended", "error"]) {
   await page.setContent(`<style>${css}</style><div data-resource-detail><div class="resource-tabpanel" data-view="overview"><div class="resource-overview"><section class="resource-facts">Facts</section></div><div class="resource-log-slot" data-full="false"><section class="resource-log-viewer" data-compact="true"><header class="log-heading">Live logs</header><div class="log-output">${state === "populated" ? "INFO served" : state}</div><footer class="log-footer">${state}</footer></section></div></div></div>`);
   const bounds = await page.locator(".resource-log-slot").evaluate((slot) => {
    const card = slot.querySelector(".resource-log-viewer")!;
    const parent = slot.parentElement!.getBoundingClientRect();
    return { available: parent.width, slot: slot.getBoundingClientRect().width, card: card.getBoundingClientRect().width };
   });
   expect(Math.abs(bounds.available - bounds.slot), `${width} ${state} slot`).toBeLessThan(2);
   expect(Math.abs(bounds.slot - bounds.card), `${width} ${state} card`).toBeLessThan(2);
  }
 }
});
