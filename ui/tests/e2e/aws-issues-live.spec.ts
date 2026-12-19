// AWS Issues pages on a real server: the queue (Open and Rejected tabs, the
// scope bar and filters, paging, "The list has changed"), bulk reject,
// the issue page per rule family, the reject dialog by keyboard, the
// not-assessed area, the Coverage notes, the Settings optional data, the
// Collection cost card's "Calls by read" and the printed report, at desktop
// and phone width in both themes.
//
// The stack is the harness's aws-changes.sh browser-up with
// AWS_CHANGES_ACCOUNTS=estate and the fakeaws estate-hub-spoke scenario: the
// real server binary (harness_awsendpoint build, file storage) reading the
// four estate accounts from tests/fakeaws, where the real rules raise the
// estate issues. Nothing reaches AWS.
//
// Some states the estate cannot reach are drawn by changing one live answer
// in the browser (page.route): a capped report, a priced detached-volume issue, hostile text, a role
// without the issues write permission, and the loading, error and empty
// states. Their captures carry "fixture" in the state name.
//
// Every capture is taken after the state it shows is asserted, into the
// run's HARNESS_IMAGES_DIR through capturePath. What the page showed (text
// contrast below WCAG AA, wire words, horizontal overflow, focus order,
// copied text) goes to $HARNESS_RESULTS_DIR/aws-issues-live.jsonl.
//
// Env: E2E_AWS_ISSUES=1 (required), AWS_ISSUES_SCALE (default 2),
// AWS_ISSUES_VIEWPORTS=desktop,mobile, AWS_ISSUES_THEMES=dark,light.
import { expect, test, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

const LIVE = process.env.E2E_AWS_ISSUES === "1";
test.skip(!LIVE, "needs the estate browser stack (aws-changes.sh browser-up with AWS_CHANGES_ACCOUNTS=estate)");
test.describe.configure({ mode: "serial" });

const ALL_VIEWPORTS = [
  { name: "desktop", width: 1440, height: 900 },
  { name: "mobile", width: 390, height: 844 },
] as const;
type Viewport = (typeof ALL_VIEWPORTS)[number];
const want = (name: string) => (process.env[name] ?? "").split(",").map((v) => v.trim()).filter(Boolean);
const VIEWPORTS = ALL_VIEWPORTS.filter((v) => want("AWS_ISSUES_VIEWPORTS").length === 0 || want("AWS_ISSUES_VIEWPORTS").includes(v.name));
const DESKTOP = ALL_VIEWPORTS[0];
const ALL_THEMES = ["dark", "light"] as const;
type Theme = (typeof ALL_THEMES)[number];
const THEMES = ALL_THEMES.filter((t) => want("AWS_ISSUES_THEMES").length === 0 || want("AWS_ISSUES_THEMES").includes(t));
const SCALE = Number(process.env.AWS_ISSUES_SCALE || "2");
const COMBOS = VIEWPORTS.flatMap((v) => THEMES.map((t) => ({ viewport: v, theme: t })));

const ISSUES_API = "/api/admin/aws/issues";
const HOSTILE = `<img src=x onerror="window.__xss=1"> **x** [label](https://evil.example) <a href="https://evil.example">y</a> \`tick\``;
const LONG_NAME = "checkout-" + "very-long-resource-name-".repeat(8) + "end";

// Wire words that must never reach the screen.
const RAW_CODES = [
  "not_read_yet", "not_read", "read_failed", "access_denied", "cant_confirm", "act_now", "worth_a_look", "first_read",
  "target_health", "[object Object]", "undefined", "NaN", "Invalid Date",
];

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

interface Watch {
  console: string[];
  http: string[];
}

async function newPage(browser: Browser, viewport: Viewport, theme: Theme): Promise<{ page: Page; watch: Watch }> {
  const context = await browser.newContext({
    viewport: { width: viewport.width, height: viewport.height },
    deviceScaleFactor: SCALE,
    colorScheme: theme,
    locale: "en-US",
    timezoneId: "UTC",
    permissions: ["clipboard-read", "clipboard-write"],
  });
  contexts.push(context);
  await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  const page = await context.newPage();
  const watch: Watch = { console: [], http: [] };
  page.on("console", (m) => {
    if (m.type() === "error" && !(m.location()?.url ?? "").includes("/enterprise/api/sso/")) watch.console.push(m.text().slice(0, 200));
  });
  page.on("response", (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith("/api/") && r.status() >= 400) watch.http.push(`${r.status()} ${u.pathname}${u.search}`);
  });
  await page.emulateMedia({ colorScheme: theme });
  await openApp(page, "/aws/issues");
  return { page, watch };
}

async function open(browser: Browser, viewport: Viewport, theme: Theme, url: string) {
  const r = await newPage(browser, viewport, theme);
  r.watch.console.length = 0;
  r.watch.http.length = 0;
  await r.page.goto(url);
  return r;
}

async function settle(page: Page) {
  await page.waitForLoadState("networkidle").catch(() => {});
  await expect(page.locator("[data-loading]")).toHaveCount(0, { timeout: 30_000 });
  await page.waitForTimeout(300);
}

/** The whole page: grow the viewport by what the main scroller hides, then shoot. */
/**
 * Ready for a screenshot: fonts loaded, no finite animation or transition
 * running, and `selector` holding the same box across two frames.
 */
async function steady(page: Page, selector: string) {
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  await expect
    .poll(
      () =>
        page.evaluate(
          (sel) =>
            new Promise<boolean>((resolve) => {
              const el = document.querySelector(sel);
              if (!el) return resolve(false);
              const a = el.getBoundingClientRect();
              requestAnimationFrame(() =>
                requestAnimationFrame(() => {
                  const b = el.getBoundingClientRect();
                  // A spinner loops for ever; only animations that end are waited for.
                  const moving = document.getAnimations().some((x) => x.playState === "running" && x.effect?.getTiming().iterations !== Infinity);
                  resolve(!moving && a.x === b.x && a.y === b.y && a.width === b.width && a.height === b.height);
                }),
              );
            }),
          selector,
        ),
      { timeout: 10_000 },
    )
    .toBe(true);
}

async function shot(page: Page, viewport: Viewport, theme: Theme, surface: string, state: string) {
  const out = capturePath(surface, viewport.width, theme, state);
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  await page.waitForTimeout(300);
  await page.screenshot({ path: out, animations: "disabled", fullPage: true });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
  return out;
}

/** The viewport only, for dialogs, menus and focus rings. */
async function shotView(page: Page, viewport: Viewport, theme: Theme, surface: string, state: string) {
  const out = capturePath(surface, viewport.width, theme, state);
  await page.waitForTimeout(250);
  await page.screenshot({ path: out, animations: "disabled" });
  return out;
}

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-issues-live.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) + "\n");
}

/** Visible text below WCAG AA (4.5:1, 3:1 for large text), with the colours it was drawn in. */
async function contrastFailures(page: Page, root = "main"): Promise<string[]> {
  return page.evaluate((rootSel) => {
    const parse = (c: string): [number, number, number, number] | null => {
      const m = c.match(/rgba?\(([^)]+)\)/);
      if (!m) return null;
      const p = m[1].split(/[ ,/]+/).filter(Boolean).map(Number);
      return [p[0], p[1], p[2], p.length > 3 ? p[3] : 1];
    };
    const over = (top: number[], bottom: number[]) => {
      const a = top[3];
      return [top[0] * a + bottom[0] * (1 - a), top[1] * a + bottom[1] * (1 - a), top[2] * a + bottom[2] * (1 - a), 1];
    };
    const lum = (c: number[]) => {
      const f = (v: number) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
      };
      return 0.2126 * f(c[0]) + 0.7152 * f(c[1]) + 0.0722 * f(c[2]);
    };
    const bgOf = (el: Element): number[] => {
      const chain: Element[] = [];
      for (let e: Element | null = el; e; e = e.parentElement) chain.push(e);
      let bg = [255, 255, 255, 1];
      for (const c of [getComputedStyle(document.documentElement).backgroundColor, getComputedStyle(document.body).backgroundColor]) {
        const p = parse(c);
        if (p && p[3] > 0) bg = over(p, bg);
      }
      for (const e of chain.reverse()) {
        if (e === document.documentElement || e === document.body) continue;
        const p = parse(getComputedStyle(e).backgroundColor);
        if (p && p[3] > 0) bg = over(p, bg);
      }
      return bg;
    };
    const out: string[] = [];
    const seen = new Set<Element>();
    const walker = document.createTreeWalker(document.querySelector(rootSel) ?? document.body, NodeFilter.SHOW_TEXT);
    for (let n = walker.nextNode(); n; n = walker.nextNode()) {
      const text = (n.textContent ?? "").trim();
      const el = n.parentElement;
      if (!text || !el || seen.has(el)) continue;
      seen.add(el);
      const st = getComputedStyle(el);
      const r = el.getBoundingClientRect();
      if (st.visibility === "hidden" || st.display === "none" || r.width === 0 || r.height === 0) continue;
      if (el.closest("[aria-hidden='true'], button:disabled, [disabled], svg, .sr-only")) continue;
      let opacity = 1;
      for (let e: Element | null = el; e; e = e.parentElement) opacity *= Number(getComputedStyle(e).opacity || "1");
      const fg0 = parse(st.color);
      if (!fg0) continue;
      const bg = bgOf(el);
      const fg = over([fg0[0], fg0[1], fg0[2], fg0[3] * opacity], bg);
      const l1 = lum(fg);
      const l2 = lum(bg);
      const ratio = (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
      const size = parseFloat(st.fontSize);
      const bold = Number(st.fontWeight) >= 700;
      const large = size >= 24 || (bold && size >= 18.66);
      if (ratio < (large ? 3 : 4.5)) out.push(`${ratio.toFixed(2)} "${text.slice(0, 50)}" ${st.color} on rgb(${bg.slice(0, 3).map(Math.round).join(",")}) ${size}px`);
    }
    return out;
  }, root);
}

/** Horizontal overflow of the page, and elements in main wider than their box that clip text. */
async function overflow(page: Page): Promise<{ page: number; clipped: string[] }> {
  return page.evaluate(() => {
    const doc = document.documentElement;
    const clipped: string[] = [];
    for (const el of Array.from(document.querySelectorAll("main *"))) {
      const st = getComputedStyle(el);
      if (el.scrollWidth > el.clientWidth + 1 && st.overflowX === "hidden" && st.textOverflow !== "ellipsis" && el.clientWidth > 0) {
        clipped.push(`${el.tagName.toLowerCase()}.${(el.getAttribute("class") ?? "").split(" ").slice(0, 3).join(".")}: "${(el.textContent ?? "").trim().slice(0, 60)}"`);
      }
    }
    return { page: Math.max(0, doc.scrollWidth - doc.clientWidth), clipped: clipped.slice(0, 10) };
  });
}

async function rawCodes(page: Page): Promise<string[]> {
  const text = await page.locator("main").innerText();
  return RAW_CODES.filter((c) => new RegExp(`(^|[^A-Za-z_])${c.replace(/[[\]]/g, "\\$&")}($|[^A-Za-z_])`).test(text));
}

async function checks(page: Page, name: string, extra: Record<string, unknown> = {}, watch?: Watch) {
  const data = {
    contrast: await contrastFailures(page),
    raw: await rawCodes(page),
    overflow: await overflow(page),
    console: watch?.console ?? [],
    http: watch?.http ?? [],
    ...extra,
  };
  record(name, data);
  return data;
}

/** One API call in the page, with the page's session. */
async function apiCall<T = unknown>(page: Page, method: string, url: string, body?: unknown): Promise<{ status: number; body: T }> {
  return page.evaluate(
    async ({ method, url, body }) => {
      const res = await fetch(url, {
        method,
        credentials: "same-origin",
        headers: body ? { "Content-Type": "application/json" } : {},
        body: body ? JSON.stringify(body) : undefined,
      });
      const text = await res.text();
      let parsed: unknown = text;
      try {
        parsed = JSON.parse(text);
      } catch {
        /* text */
      }
      return { status: res.status, body: parsed };
    },
    { method, url, body },
  ) as Promise<{ status: number; body: T }>;
}

interface Issue {
  id: string;
  rule: string;
  kind: string;
  severity: string;
  tier: string;
  title: string;
  state: string;
  account: string;
  region?: string;
  evidence?: Array<{ text: string; status: string; source?: string; reason?: string }>;
  steps?: Array<{ text: string; command?: string; console?: string }>;
  cause?: { status: string };
}

async function allIssues(page: Page, state = ""): Promise<Issue[]> {
  const r = await apiCall<{ items?: Issue[] }>(page, "GET", `${ISSUES_API}?limit=200${state ? `&state=${state}` : ""}`);
  expect(r.status).toBe(200);
  return r.body.items ?? [];
}

const RELIABILITY_TARGETS = /target-group/;
const IDENTITY_RULES = /access-key|root|mfa|trust|ci-/;
const EXPOSURE_RULES = /internet-path|public-bucket|eks-endpoint|api-no-auth|function-url|public-snapshot|public-db-snapshot|public-repository/;

/** The issues the page tests open: one per family, chosen from the live list. */
async function picks(page: Page) {
  const items = await allIssues(page);
  const has = (i: Issue, s: string) => (i.evidence ?? []).some((e) => e.status === s);
  const pick = {
    reliability: items.find((i) => RELIABILITY_TARGETS.test(i.rule) && (i.evidence ?? []).some((e) => (e.source ?? "").startsWith("target_health:"))),
    exposure:
      items.find((i) => EXPOSURE_RULES.test(i.rule) && has(i, "proven") && has(i, "assumed")) ??
      items.find((i) => /internet-path/.test(i.rule)) ??
      items.find((i) => EXPOSURE_RULES.test(i.rule)),
    identity: items.find((i) => IDENTITY_RULES.test(i.rule) && (i.steps ?? []).some((s) => s.command)) ?? items.find((i) => IDENTITY_RULES.test(i.rule)),
    volumes: items.find((i) => i.rule === "detached-volumes"),
  };
  return { items, pick };
}

// ---------------------------------------------------------------------------

test("inventory of the live estate issues", async ({ browser }) => {
  const { page } = await open(browser, DESKTOP, "dark", "/aws/issues");
  await settle(page);
  const { items, pick } = await picks(page);
  const head = await apiCall<{ summary?: unknown; not_assessed?: unknown }>(page, "GET", `${ISSUES_API}?limit=1`);
  record("inventory", {
    count: items.length,
    summary: head.body.summary,
    byRule: items.reduce<Record<string, number>>((m, i) => ((m[`${i.kind}/${i.rule}/${i.severity}`] = (m[`${i.kind}/${i.rule}/${i.severity}`] ?? 0) + 1), m), {}),
    picks: Object.fromEntries(Object.entries(pick).map(([k, v]) => [k, v ? { id: v.id, rule: v.rule, title: v.title } : null])),
    notAssessed: head.body.not_assessed,
  });
  expect(items.length).toBeGreaterThan(0);
});

for (const { viewport, theme } of COMBOS) {
  test(`queue ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/issues");
    await settle(page);
    await expect(page.locator("[data-queue] li[data-issue]").first()).toBeVisible();
    const kinds = await page.locator("[data-queue] [data-severity]").evaluateAll((els) => [...new Set(els.map((e) => e.getAttribute("data-severity")))]);
    const summary = await page.locator("[data-numbers]").innerText();
    await checks(page, `queue ${viewport.name} ${theme}`, { severities: kinds, summary, rows: await page.locator("[data-queue] li[data-issue]").count() }, watch);
    await shot(page, viewport, theme, "aws-issues-queue", "open");
    const na = page.locator("[data-not-assessed]");
    if (await na.count()) {
      await na.scrollIntoViewIfNeeded();
      await na.screenshot({ path: capturePath("aws-issues-not-assessed", viewport.width, theme, "live"), animations: "disabled" });
      await page.locator("[data-not-assessed-toggle]").click();
      await na.screenshot({ path: capturePath("aws-issues-not-assessed", viewport.width, theme, "live-expanded"), animations: "disabled" });
    }
  });

  test(`filters ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/issues?region=eu-south-2&tier=act_now&kind=security");
    await settle(page);
    await expect(page.locator("[data-tier-filter]")).toBeVisible();
    await checks(page, `filters ${viewport.name} ${theme}`, { rows: await page.locator("[data-queue] li[data-issue]").count() }, watch);
    await shot(page, viewport, theme, "aws-issues-queue", "filtered-region-tier-kind");
    // Search typed like a user: the URL takes q once typing stops.
    await page.goto("/aws/issues");
    await settle(page);
    await page.locator("[data-search]").click();
    await page.keyboard.type("bucket");
    await expect(page).toHaveURL(/q=bucket/);
    await settle(page);
    record(`search ${viewport.name} ${theme}`, { rows: await page.locator("[data-queue] li[data-issue]").count() });
    await shot(page, viewport, theme, "aws-issues-queue", "search");
    // A search that matches nothing: the filtered empty words, the summary kept.
    await page.goto("/aws/issues?q=zz-no-such-issue");
    await settle(page);
    await expect(page.locator("[data-empty-list]")).toHaveText("No open issues match these filters");
    await shot(page, viewport, theme, "aws-issues-queue", "empty-filtered");
  });
}

for (const { viewport, theme } of COMBOS) {
  test(`paging and list changed ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await newPage(browser, viewport, theme);
    await page.clock.install();
    // The viewer's page size starts at the default: 20 rows a page.
    await page.addInitScript(() => {
      if (!sessionStorage.getItem("issues-paging-reset")) {
        localStorage.removeItem("versus.aws.issues.pageSize");
        sessionStorage.setItem("issues-paging-reset", "1");
      }
    });
    await page.goto("/aws/issues");
    await settle(page);
    const range = page.locator("[data-paging] [data-range]");
    await expect(range).toHaveText(/^1–20/);
    await expect(page.locator("[data-queue] li[data-issue]")).toHaveCount(20);
    await expect(page.locator("[data-previous]")).toHaveAttribute("aria-disabled", "true");
    const firstRow = await page.locator("[data-queue] li[data-issue]").first().getAttribute("data-issue");
    await page.locator("[data-next]").click();
    await expect(range).toHaveText(/^21–/);
    await settle(page);
    // Only page 2's rows show.
    expect(await page.locator(`[data-queue] li[data-issue="${firstRow}"]`).count()).toBe(0);
    await checks(page, `paging ${viewport.name} ${theme}`, { range: await range.innerText(), rows: await page.locator("[data-queue] li[data-issue]").count() }, watch);
    await shot(page, viewport, theme, "aws-issues-queue", "page-2");
    // Something changes on the server: one issue is rejected elsewhere.
    const first = (await allIssues(page))[0];
    const rej = await apiCall(page, "POST", `${ISSUES_API}/${encodeURIComponent(first.id)}/reject`, { reason: "Changed elsewhere for the list-changed check" });
    expect(rej.status).toBe(200);
    try {
      await page.clock.fastForward(61_000);
      await expect(page.locator("[data-list-changed]")).toBeVisible({ timeout: 20_000 });
      await expect(page.locator("[data-list-changed]")).toContainText("The list has changed.");
      await checks(page, `list changed ${viewport.name} ${theme}`, {}, watch);
      await page.locator("[data-list-changed]").scrollIntoViewIfNeeded();
      await shotView(page, viewport, theme, "aws-issues-queue", "list-changed-page-2");
      await page.getByRole("button", { name: "Show latest" }).click();
      await expect(page.locator("[data-list-changed]")).toHaveCount(0);
      await expect(range).toHaveText(/^1–/);
      await expect.poll(() => page.evaluate(() => document.activeElement?.getAttribute("aria-label"))).toBe("Issue list");
      record(`show latest ${viewport.name} ${theme}`, { focus: "Issue list", rows: await page.locator("[data-queue] li[data-issue]").count() });
    } finally {
      await apiCall(page, "POST", `${ISSUES_API}/${encodeURIComponent(first.id)}/reopen`);
    }
    // A larger page size is kept for the next visit, and starts again from page 1.
    await page.getByRole("button", { name: "Rows per page" }).click();
    await page.getByRole("option", { name: "50" }).click();
    await expect(range).toHaveText(/^1–/);
    await settle(page);
    await page.reload();
    await settle(page);
    await expect(page.getByRole("button", { name: "Rows per page" })).toContainText("50");
    record(`page size ${viewport.name} ${theme}`, { range: await range.innerText(), rows: await page.locator("[data-queue] li[data-issue]").count() });
  });
}

const BULK_REASON = `Known and accepted for the test estate ${HOSTILE} — ${"long reason text ".repeat(12)}`.slice(0, 480);

test("bulk reject desktop dark (real submit)", async ({ browser }) => {
  const { page, watch } = await open(browser, DESKTOP, "dark", "/aws/issues?tier=worth_a_look");
  await settle(page);
  const boxes = page.locator("[data-queue] li[data-issue] input[data-select]");
  await expect(boxes.first()).toBeVisible();
  await boxes.nth(0).check();
  await boxes.nth(1).check();
  await expect(page.locator("[data-bulk-bar]")).toContainText("2 selected");
  await page.locator("[data-bulk-reject]").click();
  await page.locator("[data-reason]").fill(BULK_REASON);
  await page.locator("[data-review]").fill("2027-01-15");
  await page.locator("[data-reject-submit]").click();
  await expect(page.locator("[data-bulk-bar]")).toHaveCount(0);
  await page.locator('[data-tab="rejected"]').click();
  await expect(page.locator("li[data-rejected]")).toHaveCount(2);
  // A third, without a review date, from the Open tab.
  await page.locator('[data-tab="open"]').click();
  await settle(page);
  await page.locator("[data-queue] li[data-issue] input[data-select]").first().check();
  await page.locator("[data-bulk-reject]").click();
  await page.locator("[data-reason]").fill("Reporting copy, rebuilt each night from the warehouse");
  await page.locator("[data-reject-submit]").click();
  await expect(page.locator("[data-bulk-bar]")).toHaveCount(0);
  const rejected = await allIssues(page, "rejected");
  // Hostile text stays text.
  const injected = await page.evaluate(() => (window as unknown as { __xss?: number }).__xss ?? 0);
  record("bulk reject", { rejected: rejected.map((i) => ({ id: i.id, title: i.title })), injected, http: watch.http });
  expect(rejected.length).toBeGreaterThanOrEqual(3);
  expect(injected).toBe(0);
});

for (const { viewport, theme } of COMBOS) {
  test(`rejected tab and bulk bar ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/issues?tab=rejected");
    await settle(page);
    await expect(page.locator("li[data-rejected]").first()).toBeVisible();
    const lines = await page.locator("[data-rejected-line]").allInnerTexts();
    // Each rejected title and its line keep a readable width, with or without a review date.
    const widths = await page.locator("li[data-rejected]").evaluateAll((rows) =>
      rows.map((r) => ({
        review: r.querySelector("[data-review-on]") !== null,
        title: Math.round(r.querySelector("a")?.getBoundingClientRect().width ?? 0),
        line: Math.round(r.querySelector("[data-rejected-line]")?.getBoundingClientRect().width ?? 0),
      })),
    );
    record(`rejected widths ${viewport.name} ${theme}`, { widths });
    for (const w of widths) expect(Math.min(w.title, w.line)).toBeGreaterThan(viewport.width < 600 ? viewport.width * 0.6 : 400);
    const evil = await page.locator('main a[href*="evil.example"], main img[src="x"]').count();
    await checks(page, `rejected ${viewport.name} ${theme}`, { lines, reviewOn: await page.locator("[data-review-on]").allInnerTexts(), evilElements: evil }, watch);
    expect(evil).toBe(0);
    await shot(page, viewport, theme, "aws-issues-rejected", "tab");
    // The bulk bar and its dialog over the Open tab (cancelled, nothing written).
    await page.locator('[data-tab="open"]').click();
    await settle(page);
    const boxes = page.locator("[data-queue] li[data-issue] input[data-select]");
    await boxes.nth(0).check();
    await boxes.nth(1).check();
    await expect(page.locator("[data-bulk-bar]")).toContainText("2 selected");
    await page.locator("[data-bulk-bar]").scrollIntoViewIfNeeded();
    await shotView(page, viewport, theme, "aws-issues-queue", "bulk-bar");
    await page.locator("[data-bulk-reject]").click();
    await expect(page.getByRole("dialog")).toBeVisible();
    await page.locator("[data-reason]").fill("Static website assets, public on purpose");
    await checks(page, `bulk dialog ${viewport.name} ${theme}`, { dialogContrast: await contrastFailures(page, "[role=dialog]") });
    await shotView(page, viewport, theme, "aws-issues-queue", "bulk-reject-dialog");
    await page.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByRole("dialog")).toHaveCount(0);
  });
}

/** Text copied by a Copy button, read back from the clipboard. */
async function copied(page: Page, button: ReturnType<Page["locator"]>): Promise<string> {
  await page.evaluate(() => navigator.clipboard.writeText(""));
  await button.click();
  // Wait for the copy itself, not for a fixed time.
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText()), { timeout: 5_000 }).not.toBe("");
  return page.evaluate(() => navigator.clipboard.readText());
}

async function issuePage(browser: Browser, viewport: Viewport, theme: Theme, family: string, state: string, change?: (i: Record<string, unknown>) => void) {
  const probe = await newPage(browser, viewport, theme);
  const { pick } = await picks(probe.page);
  const issue = (pick as Record<string, Issue | undefined>)[family];
  test.skip(!issue, `the estate has no ${family} issue to open`);
  const page = probe.page;
  if (change) {
    await page.route(
      (u) => u.pathname === `${ISSUES_API}/${encodeURIComponent(issue!.id)}` || u.pathname === `${ISSUES_API}/${issue!.id}`,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as { issue: Record<string, unknown> };
        change(body.issue);
        await route.fulfill({ response: res, json: body });
      },
    );
  }
  probe.watch.http.length = 0;
  await page.goto(`/aws/issues/${encodeURIComponent(issue!.id)}`);
  await settle(page);
  await expect(page.locator("[data-issue-head]")).toBeVisible();
  await expect(page.locator('[data-section="impact"] [data-loading], [data-section="impact"] .animate-pulse')).toHaveCount(0, { timeout: 20_000 });
  const info = {
    id: issue!.id,
    rule: issue!.rule,
    title: await page.locator("[data-issue-head] h2").innerText(),
    titleWidth: Math.round((await page.locator("[data-issue-head] h2").boundingBox())?.width ?? 0),
    evidence: await page.locator("[data-evidence]").evaluateAll((els) => els.map((e) => `${e.getAttribute("data-evidence")}: ${(e.textContent ?? "").slice(0, 120)}`)),
    targetHealth: await page.locator("[data-target-health]").count(),
    cause: await page.locator('[data-section="likely-cause"]').innerText(),
    commands: await page.locator("[data-command] pre").allInnerTexts(),
    consoleSteps: await page.locator("[data-step]").filter({ hasText: "Console:" }).count(),
    impact: (await page.locator('[data-section="impact"]').innerText()).slice(0, 300),
    impactNodes: await page.locator('[data-section="impact"] [data-node]').count(),
    activity: await page.locator("[data-event]").evaluateAll((els) => els.map((e) => (e.textContent ?? "").slice(0, 120))),
    // Where each column's last card ends; on a wide screen the two ends match.
    columnEnds: await page.locator("[data-issue-columns] > [data-column]").evaluateAll((cols) =>
      cols.map((c) => Math.round((c.lastElementChild as HTMLElement | null)?.getBoundingClientRect().bottom ?? 0)),
    ),
  };
  let copy: { want: string; got: string } | null = null;
  const first = page.locator("[data-command]").first();
  if (await first.count()) {
    const wantText = await first.locator("pre").innerText();
    copy = { want: wantText, got: await copied(page, first.getByRole("button", { name: "Copy command" })) };
  }
  const result = await checks(page, `issue ${family} ${state} ${viewport.name} ${theme}`, { ...info, copy }, probe.watch);
  await shot(page, viewport, theme, `aws-issue-${family}`, state);
  return { page, issue: issue!, info, copy, result };
}

for (const { viewport, theme } of COMBOS) {
  for (const family of ["reliability", "exposure", "identity", "volumes"]) {
    test(`issue page ${family} ${viewport.name} ${theme}`, async ({ browser }) => {
      const r = await issuePage(browser, viewport, theme, family, "live");
      expect(r.info.cause.length).toBeGreaterThan(0);
      if (r.copy) expect(r.copy.got).toBe(r.copy.want);
      if (family === "reliability") expect(r.info.targetHealth).toBe(1);
      // On a wide screen the left and right columns end at the same height.
      if (viewport.width >= 1024) expect(Math.abs(r.info.columnEnds[0] - r.info.columnEnds[1])).toBeLessThanOrEqual(1);
      // The title keeps a readable width at every viewport, and no wire word shows.
      expect(r.info.titleWidth).toBeGreaterThan(viewport.width < 600 ? viewport.width * 0.6 : 400);
      expect(r.result.raw).toEqual([]);
    });
  }

  test(`issue page volumes priced ${viewport.name} ${theme}`, async ({ browser }) => {
    const r = await issuePage(browser, viewport, theme, "volumes", "fixture-cost-known", (issue) => {
      const ev = (issue.evidence as Array<Record<string, string>>) ?? [];
      for (const e of ev) {
        if (/^Monthly cost/.test(e.text)) {
          e.text = "Monthly cost: $118.40 (Cost Optimization Hub)";
          e.status = "proven";
          delete e.reason;
        }
      }
    });
    await expect(r.page.locator("[data-evidence]").filter({ hasText: "Monthly cost: $118.40" })).toBeVisible();
  });

  test(`issue page hostile text ${viewport.name} ${theme}`, async ({ browser }) => {
    const r = await issuePage(browser, viewport, theme, "exposure", "fixture-hostile-text", (issue) => {
      issue.title = `Bucket ${LONG_NAME} ${HOSTILE} is public`;
      const ev = (issue.evidence as Array<Record<string, string>>) ?? [];
      if (ev[0]) ev[0].text = `Policy names ${HOSTILE} on ${LONG_NAME}`;
      issue.steps = [
        { text: `Block public access on ${HOSTILE}`, command: `aws s3api put-public-access-block --bucket '${LONG_NAME}[label](https://evil.example) **x** <a href="https://evil.example">y</a>' --public-access-block-configuration BlockPublicAcls=true` },
        { text: "Or review it in the console", console: `S3 › Buckets › ${HOSTILE}` },
      ];
    });
    const evil = await r.page.locator('main a[href*="evil.example"], main img[src="x"], main strong').count();
    const injected = await r.page.evaluate(() => (window as unknown as { __xss?: number }).__xss ?? 0);
    record(`hostile ${viewport.name} ${theme}`, { evil, injected, overflow: r.result.overflow });
    expect(evil).toBe(0);
    expect(injected).toBe(0);
    await expect(r.page.locator("[data-issue-head] h2")).toContainText("**x** [label](https://evil.example)");
  });
}

/** Tab until the focused element matches, recording each stop. */
async function tabTo(page: Page, selector: string, max = 60): Promise<string[]> {
  const stops: string[] = [];
  for (let i = 0; i < max; i++) {
    await page.keyboard.press("Tab");
    const here = await page.evaluate((sel) => {
      const el = document.activeElement as HTMLElement | null;
      if (!el) return { name: "", hit: false, ring: false };
      const st = getComputedStyle(el);
      const ring = (st.outlineStyle !== "none" && parseFloat(st.outlineWidth) > 0) || (st.boxShadow !== "none" && st.boxShadow !== "");
      const name = `${el.tagName.toLowerCase()}${el.getAttribute("role") ? `[${el.getAttribute("role")}]` : ""} "${(el.getAttribute("aria-label") || el.textContent || "").trim().slice(0, 40)}"${ring ? "" : " (NO VISIBLE RING)"}`;
      return { name, hit: el.matches(sel), ring };
    }, selector);
    stops.push(here.name);
    if (here.hit) return stops;
  }
  throw new Error(`never reached ${selector}: ${stops.join(" | ")}`);
}

for (const { viewport, theme } of COMBOS) {
  test(`reject dialog by keyboard ${viewport.name} ${theme}`, async ({ browser }) => {
    const probe = await newPage(browser, viewport, theme);
    const { pick } = await picks(probe.page);
    const issue = pick.exposure ?? pick.identity;
    test.skip(!issue, "no issue to reject");
    const page = probe.page;
    await page.goto(`/aws/issues/${encodeURIComponent(issue!.id)}`);
    await settle(page);
    await page.locator("body").click({ position: { x: 1, y: 1 } });
    const stops = await tabTo(page, "[data-reject]");
    await shotView(page, viewport, theme, "aws-issue-exposure", "focus-on-reject");
    await page.keyboard.press("Enter");
    const dialog = page.getByRole("dialog");
    await expect(dialog).toBeVisible();
    const firstFocus = await page.evaluate(() => `${document.activeElement?.tagName.toLowerCase()} "${(document.activeElement?.getAttribute("aria-label") || document.activeElement?.textContent || "").trim().slice(0, 30)}"`);
    // Submit with no reason by keyboard: the field says why.
    guardTab: for (let i = 0; i < 8; i++) {
      if (await page.locator("[data-reject-submit]").evaluate((el) => el === document.activeElement)) break guardTab;
      await page.keyboard.press("Tab");
    }
    await page.keyboard.press("Enter");
    await expect(page.locator("[data-reason-error]")).not.toBeEmpty();
    const emptyError = await page.locator("[data-reason-error]").innerText();
    await shotView(page, viewport, theme, "aws-issue-reject-dialog", "reason-required");
    await page.keyboard.press("Shift+Tab");
    const inDialogOrder: string[] = [firstFocus];
    for (let i = 0; i < 4; i++) {
      inDialogOrder.push(await page.evaluate(() => `${document.activeElement?.tagName.toLowerCase()} "${(document.activeElement?.getAttribute("aria-label") || document.activeElement?.textContent || "").trim().slice(0, 30)}"`));
      await page.keyboard.press("Tab");
    }
    await page.locator("[data-reason]").focus();
    await page.keyboard.type("Endpoint is behind the company VPN allowlist; public access is blocked at the edge");
    await expect(page.locator("[data-reason-count]")).toContainText("/500");
    await steady(page, "[role=dialog]");
    await checks(page, `reject dialog ${viewport.name} ${theme}`, { stops, firstFocus, emptyError, inDialogOrder, dialogContrast: await contrastFailures(page, "[role=dialog]") });
    await shotView(page, viewport, theme, "aws-issue-reject-dialog", "no-date");
    await page.keyboard.press("Tab");
    await expect(page.locator("[data-review]")).toBeFocused();
    // Chromium draws this date field as dd/mm/yyyy here (seen in the captures): type the segments in that order.
    await page.keyboard.type("15012027");
    await expect(page.locator("[data-review]")).toHaveValue("2027-01-15");
    await shotView(page, viewport, theme, "aws-issue-reject-dialog", "with-date");
    // Tab to Reject and press Enter.
    let guard = 0;
    while (!(await page.locator("[data-reject-submit]").evaluate((el) => el === document.activeElement)) && guard++ < 10) await page.keyboard.press("Tab");
    await page.keyboard.press("Enter");
    await expect(dialog).toHaveCount(0);
    await expect(page.locator("[data-rejection]")).toContainText("Rejected by");
    await expect(page.locator("[data-rejection] [data-review-on]")).toHaveText("Review on 2027-01-15");
    record(`rejected line ${viewport.name} ${theme}`, { line: await page.locator("[data-rejection]").innerText() });
    await settle(page);
    await shot(page, viewport, theme, "aws-issue-exposure", "rejected");
    // Reopen by keyboard.
    await page.locator("[data-reopen]").focus();
    await page.keyboard.press("Enter");
    await expect(page.locator("[data-rejection]")).toHaveCount(0);
    await expect(page.locator("[data-reject]")).toBeVisible();
  });
}

for (const { viewport, theme } of COMBOS) {
  test(`not assessed copy and rule notes ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/issues");
    await settle(page);
    const area = page.locator("[data-not-assessed]");
    await expect(area).toBeVisible();
    // Collapsed to one summary line until asked for.
    const summary = await page.locator("[data-not-assessed-summary]").innerText();
    await expect(page.locator("[data-not-assessed-panel]")).toBeHidden();
    await page.locator("[data-not-assessed-toggle]").click();
    await expect(page.locator("[data-not-assessed-toggle]")).toHaveAttribute("aria-expanded", "true");
    const rows = await page.locator("[data-not-assessed-row]").allInnerTexts();
    const notes = await page.locator("[data-rule-note]").allInnerTexts();
    let copy = "";
    const button = page.locator("[data-copy-add]").first();
    if (await button.count()) {
      copy = await copied(page, button);
      await expect(page.getByText("Permission copied")).toBeVisible();
    }
    await checks(page, `not assessed ${viewport.name} ${theme}`, { summary, rows: rows.slice(0, 12), rowCount: rows.length, notes, copy }, watch);
    await area.scrollIntoViewIfNeeded();
    await area.screenshot({ path: capturePath("aws-issues-not-assessed", viewport.width, theme, "after-copy"), animations: "disabled" });
    // The estate has no CI role on an unknown OIDC provider, so the rule
    // note is added to the live answer (the server's own sentence).
    await page.route(
      (u) => u.pathname === ISSUES_API,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as { not_assessed?: Array<{ account: string; notes?: Array<{ rule: string; note: string }> }> };
        const first = body.not_assessed?.[0];
        if (first) first.notes = [{ rule: "ci-trust-unpinned", note: "2 CI roles use an unrecognised OIDC provider and are not judged" }];
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto("/aws/issues");
    await settle(page);
    await page.locator("[data-not-assessed-toggle]").click();
    // The live estate has its own rule notes too; the added one shows once.
    await expect(page.locator("[data-rule-note]").filter({ hasText: "2 CI roles use an unrecognised OIDC provider" })).toHaveCount(1);
    record(`rule note ${viewport.name} ${theme}`, { notes: await page.locator("[data-rule-note]").allInnerTexts() });
    await page.locator("[data-not-assessed]").scrollIntoViewIfNeeded();
    await page
      .locator("[data-not-assessed]")
      .screenshot({ path: capturePath("aws-issues-not-assessed", viewport.width, theme, "rule-note-fixture"), animations: "disabled" });
  });

  test(`coverage notes ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/coverage");
    await settle(page);
    await expect(page.locator("[data-summary-card]")).toBeVisible();
    const notes = await page.locator("[data-note]").allInnerTexts();
    await checks(page, `coverage ${viewport.name} ${theme}`, { notes }, watch);
    await shot(page, viewport, theme, "aws-coverage", "notes");
    if (notes.length) {
      await page.locator("[data-note]").first().scrollIntoViewIfNeeded();
      await shotView(page, viewport, theme, "aws-coverage", "notes-view");
    }
  });

  test(`coverage notes fixture ${viewport.name} ${theme}`, async ({ browser }) => {
    // The estate keeps no judgement live (CloudTrail reads), so the live
    // coverage answer gets the note the server writes for one.
    const { page } = await newPage(browser, viewport, theme);
    await page.route(
      (u) => u.pathname === "/api/admin/aws/coverage",
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as { notes?: unknown[] };
        body.notes = [
          { source: "rds", accounts: ["123400000004", "123400000002"], kept_from: "2026-11-30T09:12:00Z", because: "changes_not_read",
            note: "Judgement kept from 2026-11-30 09:12 UTC: CloudTrail changes could not be read." },
          { source: "rds", accounts: ["123400000004"], kept_from: "2026-11-30T10:40:00Z", because: "inventory_not_current",
            note: "Judgement kept from 2026-11-30 10:40 UTC: database inventory not current." },
        ];
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto("/aws/coverage");
    await settle(page);
    await expect(page.locator("[data-note]").first()).toContainText("Judgement kept from");
    const notes = await page.locator("[data-note]").allInnerTexts();
    await checks(page, `coverage notes fixture ${viewport.name} ${theme}`, { notes });
    await page.locator("[data-note]").first().scrollIntoViewIfNeeded();
    await shotView(page, viewport, theme, "aws-coverage", "notes-fixture");
    await shot(page, viewport, theme, "aws-coverage", "notes-fixture-full");
  });

  test(`settings optional data and calls by read ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await open(browser, viewport, theme, "/aws/settings");
    await settle(page);
    await expect(page.locator("[data-collection-cost]")).toBeVisible();
    const reads = page.locator("[data-named-reads]");
    const readRows = await page.locator("[data-read]").evaluateAll((els) => els.map((e) => (e.textContent ?? "").replace(/\s+/g, " ").trim()));
    if (await reads.count()) {
      await reads.scrollIntoViewIfNeeded();
      await reads.screenshot({ path: capturePath("aws-settings-calls-by-read", viewport.width, theme, "live"), animations: "disabled" });
    }
    await page.locator("details.card > summary").filter({ hasText: "Advanced" }).click();
    const cred = page.locator('[data-optional="credential_report"]');
    await expect(cred).toBeVisible();
    const credText = await cred.innerText();
    const credInputs = await cred.locator("input, button").count();
    await checks(page, `settings ${viewport.name} ${theme}`, { readRows, credText, credInputs, optional: await page.locator("[data-optional]").allInnerTexts() }, watch);
    await cred.scrollIntoViewIfNeeded();
    await shotView(page, viewport, theme, "aws-settings-optional-data", "credential-report");
    await shot(page, viewport, theme, "aws-settings", "issues-wave");
  });
}

// ---------------------------------------------------------------- report

async function reportPage(browser: Browser, url: string, change?: (r: Record<string, unknown>) => void) {
  const { page, watch } = await newPage(browser, DESKTOP, "light");
  await page.addInitScript(() => {
    (window as unknown as { __prints: number }).__prints = 0;
    window.print = () => {
      (window as unknown as { __prints: number }).__prints++;
    };
  });
  if (change) {
    await page.route(
      (u) => u.pathname === `${ISSUES_API}/report`,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown>;
        change(body);
        await route.fulfill({ response: res, json: body });
      },
    );
  }
  await page.goto(url);
  await expect(page.locator("[data-summary]")).toBeVisible({ timeout: 30_000 });
  await steady(page, "[data-summary]");
  return { page, watch };
}

async function printReport(page: Page, name: string, grey = false) {
  await page.emulateMedia({ media: "print", colorScheme: "light" });
  if (grey) await page.addStyleTag({ content: "html{filter:grayscale(1) !important}" });
  const dir = path.join(harnessResultsDir(), "report");
  fs.mkdirSync(dir, { recursive: true });
  const pdf = path.join(dir, `${name}.pdf`);
  // What clips the sheet in print: each ancestor's height and overflow.
  const chain = await page.evaluate(() => {
    const out: string[] = [];
    for (let e: Element | null = document.querySelector(".issues-report"); e; e = e.parentElement) {
      const st = getComputedStyle(e);
      out.push(`${e.tagName.toLowerCase()}${e.id ? "#" + e.id : ""}.${(e.getAttribute("class") ?? "").split(" ").slice(0, 2).join(".")} h=${Math.round(e.getBoundingClientRect().height)} scrollH=${e.scrollHeight} overflow=${st.overflow} position=${st.position} height=${st.height}`);
    }
    return out;
  });
  record(`print chain ${name}`, { chain });
  await page.pdf({ path: pdf, format: "A4", printBackground: true });
  // Pages in the PDF: one /Type /Page object each.
  const pages = (fs.readFileSync(pdf).toString("latin1").match(/\/Type\s*\/Page(?!s)/g) ?? []).length;
  record(`pdf pages ${name}`, { pages });
  await page.screenshot({ path: capturePath("aws-issues-report", 794, "light", name), fullPage: true, animations: "disabled" });
  await page.emulateMedia({ media: "screen", colorScheme: "light" });
  return { pdf, pages };
}

test("report printed normal and greyscale", async ({ browser }) => {
  const { page, watch } = await reportPage(browser, "/aws/issues/report?print=1");
  const prints = await page.evaluate(() => (window as unknown as { __prints: number }).__prints);
  const words = await page.locator("[data-severity-word]").allInnerTexts();
  const rows = await page.locator("[data-row]").count();
  const summary = await page.locator("[data-summary]").innerText();
  const filters = await page.locator("[data-filters]").innerText();
  await shot(page, DESKTOP, "light", "aws-issues-report", "screen");
  const pdf = await printReport(page, "print-normal");
  const greyPdf = await printReport(page, "print-greyscale", true);
  record("report normal", { prints, words: [...new Set(words)], rows, summary, filters, pdf, greyPdf, http: watch.http });
  // Every row prints: the report spans more than one sheet.
  expect(pdf.pages).toBeGreaterThan(1);
  expect(greyPdf.pages).toBeGreaterThan(1);
  expect(prints).toBe(1);
  expect(words.length).toBe(rows);
  for (const w of words) expect(w).toMatch(/^(Critical|High|Medium|Low)$/i);
});

test("report printed with filters", async ({ browser }) => {
  const { page } = await reportPage(browser, "/aws/issues/report?kind=security&severity=high&q=role&print=1");
  const filters = await page.locator("[data-filters]").innerText();
  record("report filtered", { filters, rows: await page.locator("[data-row]").count() });
  expect(filters).toContain("Security");
  await printReport(page, "print-filtered");
});

test("report printed capped (fixture)", async ({ browser }) => {
  const { page } = await reportPage(browser, "/aws/issues/report?print=1", (r) => {
    r.capped = true;
    r.rows = 1203;
    r.included = 1000;
  });
  await expect(page.locator("[data-capped]")).toBeVisible();
  record("report capped", { capped: await page.locator("[data-capped]").innerText() });
  const capped = await printReport(page, "print-capped-fixture");
  expect(capped.pages).toBeGreaterThan(1);
});

// ---------------------------------------------------------------- states

for (const { viewport, theme } of COMBOS) {
  test(`loading error and empty states ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page } = await newPage(browser, viewport, theme);
    // Loading: the list answer is held until the capture is taken.
    let release: () => void = () => {};
    const held = new Promise<void>((r) => (release = r));
    await page.route(
      (u) => u.pathname === ISSUES_API,
      async (route) => {
        await held;
        await route.continue();
      },
    );
    await page.goto("/aws/issues");
    await expect(page.locator("[data-loading]")).toBeVisible();
    await shotView(page, viewport, theme, "aws-issues-queue", "loading-fixture");
    release();
    await page.unroute((u) => u.pathname === ISSUES_API);
    // Error: the list answers 500.
    await page.route((u) => u.pathname === ISSUES_API, (route) => route.fulfill({ status: 500, json: { error: "internal error" } }));
    await page.goto("/aws/issues");
    await expect(page.getByRole("button", { name: /retry|try again/i }).first()).toBeVisible({ timeout: 30_000 });
    await checks(page, `error ${viewport.name} ${theme}`);
    await shotView(page, viewport, theme, "aws-issues-queue", "error-fixture");
    await page.unroute((u) => u.pathname === ISSUES_API);
    // Empty: every account read, nothing open.
    await page.route(
      (u) => u.pathname === ISSUES_API,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown> & { summary: Record<string, number> };
        body.items = [];
        body.next_cursor = null;
        body.summary = { ...body.summary, open: 0, critical: 0, high: 0, worth_a_look: 0 };
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto("/aws/issues");
    await settle(page);
    await expect(page.locator("[data-empty-list]")).toHaveText("No open issues");
    await shot(page, viewport, theme, "aws-issues-queue", "empty-fixture");
    await page.unroute((u) => u.pathname === ISSUES_API);
    // Nothing read: counts are dashes, never 0.
    await page.route(
      (u) => u.pathname === ISSUES_API,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown> & { summary: Record<string, number> };
        body.items = [];
        body.next_cursor = null;
        body.summary = { ...body.summary, open: 0, critical: 0, high: 0, worth_a_look: 0, accounts_read: 0 };
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto("/aws/issues");
    await settle(page);
    await expect(page.locator("[data-not-read]")).toBeVisible();
    const numbers = await page.locator("[data-numbers]").innerText();
    record(`not read ${viewport.name} ${theme}`, { numbers });
    await shot(page, viewport, theme, "aws-issues-queue", "nothing-read-fixture");
    await page.unroute((u) => u.pathname === ISSUES_API);
    // An issue no longer kept (live 404) and an issue answer that fails.
    await page.goto("/aws/issues/no-such-issue-id");
    await settle(page);
    await expect(page.locator("[data-issue-not-found]")).toBeVisible();
    await shotView(page, viewport, theme, "aws-issue", "not-kept");
    await page.route((u) => u.pathname.startsWith(`${ISSUES_API}/`), (route) => route.fulfill({ status: 503, json: { error: "unavailable" } }));
    await page.goto("/aws/issues/some-issue");
    await expect(page.getByRole("button", { name: /retry|try again/i }).first()).toBeVisible({ timeout: 30_000 });
    await shotView(page, viewport, theme, "aws-issue", "error-fixture");
  });

  test(`no issues write permission ${viewport.name} ${theme}`, async ({ browser }) => {
    const context = await browser.newContext({
      viewport: { width: viewport.width, height: viewport.height },
      deviceScaleFactor: SCALE,
      colorScheme: theme,
      locale: "en-US",
      timezoneId: "UTC",
    });
    contexts.push(context);
    await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
    const page = await context.newPage();
    await openApp(page, "/aws/issues");
    // A viewer role: the deployment is an Enterprise org and the session lists read permissions only.
    await page.route("**/enterprise/api/sso/deployment", (route) => route.fulfill({ json: { org: "northwind" } }));
    await page.route("**/enterprise/api/sso/*/session", (route) =>
      route.fulfill({ json: { org: "northwind", user: "viewer@northwind.example", role: "viewer", roles: ["viewer"], permissions: ["infrastructure:view", "incidents:view", "finops:view"] } }),
    );
    const items = await allIssues(page);
    await page.goto("/aws/issues");
    await settle(page);
    await expect(page.locator("[data-queue] li[data-issue]").first()).toBeVisible();
    const boxes = await page.locator("input[data-select]").count();
    await shot(page, viewport, theme, "aws-issues-queue", "no-write-fixture-role");
    await page.goto("/aws/issues?tab=rejected");
    await settle(page);
    const reopen = await page.locator("[data-reopen]").count();
    await shot(page, viewport, theme, "aws-issues-rejected", "no-write-fixture-role");
    await page.goto(`/aws/issues/${encodeURIComponent(items[0].id)}`);
    await settle(page);
    await expect(page.locator("[data-issue-head]")).toBeVisible();
    const actions = await page.locator("[data-actions], [data-acknowledge], [data-reject]").count();
    await shot(page, viewport, theme, "aws-issue", "no-write-fixture-role");
    record(`no write ${viewport.name} ${theme}`, { boxes, reopen, actions });
    expect(boxes).toBe(0);
    expect(reopen).toBe(0);
    expect(actions).toBe(0);
  });
}

for (const { viewport, theme } of COMBOS) {
  test(`export menu ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page } = await open(browser, viewport, theme, "/aws/issues?kind=security");
    // The report tab calls window.print(); a real print dialog in headless
    // Chromium blocks the browser, so the tab's print is a no-op here.
    await page.context().addInitScript(() => {
      window.print = () => {};
    });
    await settle(page);
    await page.locator("[data-export]").focus();
    await page.keyboard.press("ArrowDown");
    const item = page.getByRole("menuitem", { name: "PDF" });
    await expect(item).toBeFocused();
    await shotView(page, viewport, theme, "aws-issues-queue", "export-menu");
    const popup = page.context().waitForEvent("page");
    await page.keyboard.press("Enter");
    const report = await popup;
    await report.waitForLoadState();
    record(`export ${viewport.name} ${theme}`, { url: report.url().replace(/^https?:\/\/[^/]+/, "") });
    expect(report.url()).toContain("/aws/issues/report?kind=security&print=1");
    await expect(page.locator("[data-export]")).toBeFocused();
  });
}

test("focus order on the queue", async ({ browser }) => {
  const { page } = await open(browser, DESKTOP, "dark", "/aws/issues");
  await settle(page);
  await page.locator("body").click({ position: { x: 1, y: 1 } });
  const stops = await tabTo(page, '[data-queue] li[data-issue] a', 80);
  await shotView(page, DESKTOP, "dark", "aws-issues-queue", "focus-first-row");
  const rest: string[] = [];
  for (let i = 0; i < 8; i++) {
    await page.keyboard.press("Tab");
    rest.push(await page.evaluate(() => `${document.activeElement?.tagName.toLowerCase()} "${(document.activeElement?.getAttribute("aria-label") || document.activeElement?.textContent || "").trim().slice(0, 40)}"`));
  }
  record("focus order queue", { stops, rest });
});

test("cleanup: reopen every rejected issue", async ({ browser }) => {
  const { page } = await open(browser, DESKTOP, "dark", "/aws/issues");
  const rejected = await allIssues(page, "rejected");
  const results: number[] = [];
  for (const i of rejected) results.push((await apiCall(page, "POST", `${ISSUES_API}/${encodeURIComponent(i.id)}/reopen`)).status);
  record("cleanup", { reopened: rejected.length, results });
});

// ---------------------------------------------------------------------------
// Docs captures: desktop 1440, dark, deviceScaleFactor AWS_ISSUES_SCALE (2 for
// the docs). AWS_ISSUES_DOCS lists the shots: list, detail, report;
// AWS_ISSUES_DOCS_FAMILY picks the issue the detail opens (default exposure).
// Each PNG's pixel size is checked against its CSS size x scale.

const ISSUES_DOCS = want("AWS_ISSUES_DOCS");

function pngSize(file: string) {
  const b = fs.readFileSync(file);
  return { width: b.readUInt32BE(16), height: b.readUInt32BE(20) };
}

test("docs captures (desktop, dark)", async ({ browser }) => {
  test.skip(ISSUES_DOCS.length === 0, "needs AWS_ISSUES_DOCS");
  test.setTimeout(300_000);
  const viewport = DESKTOP;
  const theme: Theme = "dark";
  const { page, watch } = await open(browser, viewport, theme, "/aws/issues");
  const problems: string[] = [];
  const files: Record<string, unknown> = {};

  if (ISSUES_DOCS.includes("list")) {
    // AWS_ISSUES_DOCS_QUERY narrows the list through the page's own URL filters (for example ?kind=reliability).
    const query = process.env.AWS_ISSUES_DOCS_QUERY ?? "";
    if (query) await page.goto(`/aws/issues${query}`);
    await settle(page);
    await expect(page.locator("[data-queue] li[data-issue]").first()).toBeVisible({ timeout: 30_000 });
    // Down to the end of the list card (pager included); the rows shown match the summary's Open count.
    const rows = await page.locator("[data-queue] li[data-issue]").count();
    const open = Number(((await page.locator("[data-numbers]").innerText()).match(/Open\s+(\d+)/) ?? [])[1] ?? NaN);
    if (open !== rows) problems.push(`list: summary Open ${open}, rows ${rows}`);
    await expect(page.getByText(/^Loading/)).toHaveCount(0, { timeout: 30_000 });
    await page.mouse.move(1, 1);
    const extra = await page.evaluate(() => {
      const m = document.querySelector("main");
      return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
    });
    const height = viewport.height + extra;
    if (extra > 0) await page.setViewportSize({ width: viewport.width, height });
    await page.waitForTimeout(400);
    const bottom = await page.locator("[data-queue]").evaluate((el) => {
      const card = el.closest(".card") ?? el.parentElement ?? el;
      return Math.ceil(card.getBoundingClientRect().bottom);
    });
    // The page area only: a page cut below the list would cut the sidebar mid-item.
    const left = Math.ceil((await page.locator("aside").first().boundingBox())?.width ?? 0);
    const clip = { x: left, y: 0, width: viewport.width - left, height: Math.min(height, bottom + 10) };
    const out = capturePath("aws-docs", viewport.width, theme, "issues");
    await page.screenshot({ path: out, animations: "disabled", clip });
    const size = pngSize(out);
    if (size.width !== clip.width * SCALE || size.height !== clip.height * SCALE) problems.push(`issues: ${size.width}x${size.height} px`);
    files.issues = { out, size, rows, open, query };
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
  }

  if (ISSUES_DOCS.includes("detail")) {
    const { items, pick } = await picks(page);
    const family = process.env.AWS_ISSUES_DOCS_FAMILY || "exposure";
    // AWS_ISSUES_DOCS_MATCH (a title pattern) picks the issue instead of the family.
    const match = process.env.AWS_ISSUES_DOCS_MATCH ? new RegExp(process.env.AWS_ISSUES_DOCS_MATCH) : null;
    const issue = match ? items.find((i) => match.test(i.title)) : (pick as Record<string, Issue | undefined>)[family];
    expect(issue, `an ${family} issue to open`).toBeTruthy();
    await page.goto(`/aws/issues/${encodeURIComponent(issue!.id)}`);
    await settle(page);
    await expect(page.locator("[data-issue-head]")).toBeVisible();
    await expect(page.locator('[data-section="impact"] [data-loading], [data-section="impact"] .animate-pulse')).toHaveCount(0, { timeout: 20_000 });
    files.detailIssue = { id: issue!.id, rule: issue!.rule, title: issue!.title };
    // The page area only (topbar and content, no sidebar): the grown page would cut the sidebar mid-item.
    await expect(page.getByText(/^Loading/)).toHaveCount(0, { timeout: 30_000 });
    await page.mouse.move(1, 1);
    const extra = await page.evaluate(() => {
      const m = document.querySelector("main");
      return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
    });
    const height = viewport.height + extra;
    if (extra > 0) await page.setViewportSize({ width: viewport.width, height });
    await page.waitForTimeout(400);
    const left = Math.ceil((await page.locator("aside").first().boundingBox())?.width ?? 0);
    const clip = { x: left, y: 0, width: viewport.width - left, height };
    const out = capturePath("aws-docs", viewport.width, theme, "issue-detail");
    await page.screenshot({ path: out, animations: "disabled", clip });
    const size = pngSize(out);
    if (size.width !== clip.width * SCALE || size.height !== height * SCALE) problems.push(`issue-detail: ${size.width}x${size.height} px`);
    files["issue-detail"] = { out, size, clip };
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
  }

  if (ISSUES_DOCS.includes("report")) {
    await page.addInitScript(() => {
      window.print = () => {};
    });
    await page.goto("/aws/issues/report");
    await expect(page.locator("[data-summary]")).toBeVisible({ timeout: 30_000 });
    await steady(page, "[data-summary]");
    // A report taken before the first full read shows only "not read yet" rows: wait for the rows.
    await expect(page.locator("[data-row]").first()).toBeVisible({ timeout: 120_000 });
    // The report is one long sheet: show its head and the first rows, cut between two rows.
    const rows = page.locator("[data-row]");
    const n = Math.min(await rows.count(), Number(process.env.AWS_ISSUES_DOCS_REPORT_ROWS || "5"));
    const last = n > 0 ? await rows.nth(n - 1).boundingBox() : null;
    const height = last ? Math.ceil(last.y + last.height + 4) : viewport.height;
    await page.setViewportSize({ width: viewport.width, height });
    await page.mouse.move(1, 1);
    await page.waitForTimeout(400);
    const out = capturePath("aws-docs", viewport.width, theme, "issues-report");
    await page.screenshot({ path: out, animations: "disabled" });
    const size = pngSize(out);
    if (size.width !== viewport.width * SCALE || size.height !== height * SCALE) problems.push(`issues-report: ${size.width}x${size.height} px, want CSS ${viewport.width}x${height} x ${SCALE}`);
    files["issues-report"] = { out, size, rows: n };
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
  }

  record("docs captures", { files, problems, console: watch.console, http: watch.http });
  expect(problems).toEqual([]);
});
