// AWS Issues visual look on a real server: the "Couldn't load …" banner's
// message contrast, /kubernetes landing on the Kubernetes page (signed in and
// from a fresh session), and the issue page of each imported-finding rule
// (GuardDuty, Inspector known exploited vulnerability, Access Analyzer
// external access), at desktop and phone width in both themes.
//
// The stack is the harness's aws-changes.sh browser-up with
// AWS_CHANGES_ACCOUNTS=estate and the fakeaws estate-hub-spoke scenario.
// Nothing reaches AWS. Two states the estate cannot reach are drawn by
// changing one live answer in the browser (page.route): the load error
// (500/503) and a "Repeated denied calls" issue whose count is a lower bound
// ("At least N") with its "not read" evidence. Their captures carry
// "fixture" in the state name.
//
// Captures go to the run's HARNESS_IMAGES_DIR through capturePath; what the
// page showed goes to $HARNESS_RESULTS_DIR/aws-issue-kinds-visual.jsonl.
//
// Env: E2E_AWS_ISSUES=1 (required).
import { expect, test, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

const LIVE = process.env.E2E_AWS_ISSUES === "1";
test.skip(!LIVE, "needs the estate browser stack (aws-changes.sh browser-up with AWS_CHANGES_ACCOUNTS=estate)");
test.describe.configure({ mode: "serial" });

const VIEWPORTS = [
  { name: "1440", width: 1440, height: 900 },
  { name: "390", width: 390, height: 844 },
] as const;
type Viewport = (typeof VIEWPORTS)[number];
const THEMES = ["light", "dark"] as const;
type Theme = (typeof THEMES)[number];
const COMBOS = VIEWPORTS.flatMap((v) => THEMES.map((t) => ({ viewport: v, theme: t })));
const ISSUES_API = "/api/admin/aws/issues";
const IMPORTED = ["guardduty-finding", "known-exploited-vulnerability", "external-access"] as const;
const RAW_CODES = ["not_read", "guardduty-finding", "known-exploited-vulnerability", "external-access", "[object Object]", "undefined", "NaN", "Invalid Date"];

interface Watch {
  console: string[];
  http: string[];
}
interface Issue {
  id: string;
  rule: string;
  title: string;
  kind: string;
  severity: string;
  since_known?: boolean;
  evidence?: Array<{ text: string; status: string; source?: string }>;
}

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-issue-kinds-visual.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) + "\n");
}

async function newContext(browser: Browser, viewport: Viewport, theme: Theme) {
  const context = await browser.newContext({
    viewport: { width: viewport.width, height: viewport.height },
    deviceScaleFactor: 2,
    colorScheme: theme,
    locale: "en-US",
    timezoneId: "UTC",
  });
  contexts.push(context);
  await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  return context;
}

function watchPage(page: Page): Watch {
  const watch: Watch = { console: [], http: [] };
  page.on("console", (m) => {
    if (m.type() === "error" && !(m.location()?.url ?? "").includes("/enterprise/api/sso/")) watch.console.push(m.text().slice(0, 200));
  });
  page.on("pageerror", (e) => watch.console.push(`pageerror: ${e.message.slice(0, 200)}`));
  page.on("response", (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith("/api/") && r.status() >= 400) watch.http.push(`${r.status()} ${u.pathname}`);
  });
  return watch;
}

async function signedIn(browser: Browser, viewport: Viewport, theme: Theme, url = "/aws/issues") {
  const context = await newContext(browser, viewport, theme);
  const page = await context.newPage();
  const watch = watchPage(page);
  await page.emulateMedia({ colorScheme: theme });
  await openApp(page, url);
  return { page, watch };
}

async function settle(page: Page) {
  await page.waitForLoadState("networkidle").catch(() => {});
  await expect(page.locator("[data-loading]")).toHaveCount(0, { timeout: 30_000 });
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  await page.waitForTimeout(300); // testlint:allow settle paint before a screenshot
}

async function shot(page: Page, viewport: Viewport, theme: Theme, surface: string, state: string, full = true) {
  const out = capturePath(surface, viewport.width, theme, state);
  let extra = 0;
  if (full) {
    extra = await page.evaluate(() => {
      const m = document.querySelector("main");
      return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
    });
    if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  }
  await page.waitForTimeout(250); // testlint:allow settle paint before a screenshot
  await page.screenshot({ path: out, animations: "disabled", fullPage: full });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
  return out;
}

/** Contrast of an element's text over its painted background (alpha layers composed). */
async function contrastOf(page: Page, selector: string) {
  return page.locator(selector).first().evaluate((el) => {
    const parse = (c: string): number[] | null => {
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
    const chain: Element[] = [];
    for (let e: Element | null = el; e; e = e.parentElement) chain.push(e);
    let bg = [255, 255, 255, 1];
    for (const e of chain.reverse()) {
      const p = parse(getComputedStyle(e).backgroundColor);
      if (p && p[3] > 0) bg = over(p, bg);
    }
    const st = getComputedStyle(el);
    const fg = over(parse(st.color) ?? [0, 0, 0, 1], bg);
    const [a, b] = [lum(fg), lum(bg)];
    const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
    const rgb = (c: number[]) => `rgb(${c.slice(0, 3).map((v) => Math.round(v)).join(",")})`;
    return { text: (el.textContent ?? "").trim().slice(0, 80), color: rgb(fg), background: rgb(bg), fontSize: st.fontSize, ratio: Math.round(ratio * 100) / 100 };
  });
}

async function overflowX(page: Page) {
  return page.evaluate(() => {
    const m = document.querySelector("main");
    return {
      main: m ? Math.max(0, m.scrollWidth - m.clientWidth) : 0,
      doc: Math.max(0, document.documentElement.scrollWidth - document.documentElement.clientWidth),
    };
  });
}

async function rawCodes(page: Page) {
  const text = await page.locator("main").innerText();
  return RAW_CODES.filter((c) => text.includes(c));
}

async function liveIssues(page: Page): Promise<Issue[]> {
  const r = await page.evaluate(async (url) => {
    const res = await fetch(url, { credentials: "same-origin" });
    return { status: res.status, body: (await res.json()) as { items?: Issue[] } };
  }, `${ISSUES_API}?limit=200`);
  expect(r.status).toBe(200);
  return r.body.items ?? [];
}

// ---------------------------------------------------------------------------
// The load error banner: the message line under "Couldn't load …".

for (const { viewport, theme } of COMBOS) {
  test(`error banner contrast ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await signedIn(browser, viewport, theme);
    await settle(page);
    // Queue: the list answers 500.
    await page.route((u) => u.pathname === ISSUES_API, (route) => route.fulfill({ status: 500, json: { error: "internal error" } }));
    await page.goto("/aws/issues");
    const alert = page.getByRole("alert").filter({ hasText: "internal error" });
    await expect(alert).toBeVisible({ timeout: 30_000 });
    const queue = await contrastOf(page, '[role="alert"] .break-words');
    const queueBox = await alert.boundingBox();
    await shot(page, viewport, theme, "aws-issues-queue", "error-fixture", false);
    await alert.screenshot({ path: capturePath("aws-issues-queue-error-banner", viewport.width, theme, "fixture"), animations: "disabled" });
    await page.unroute((u) => u.pathname === ISSUES_API);
    // Issue page: the issue answers 503.
    await page.route((u) => u.pathname.startsWith(`${ISSUES_API}/`), (route) => route.fulfill({ status: 503, json: { error: "unavailable" } }));
    await page.goto("/aws/issues/some-issue");
    const alert2 = page.getByRole("alert").filter({ hasText: "unavailable" });
    await expect(alert2).toBeVisible({ timeout: 30_000 });
    const detail = await contrastOf(page, '[role="alert"] .break-words');
    await shot(page, viewport, theme, "aws-issue", "error-fixture", false);
    await alert2.screenshot({ path: capturePath("aws-issue-error-banner", viewport.width, theme, "fixture"), animations: "disabled" });
    const ox = await overflowX(page);
    record(`error banner ${viewport.name} ${theme}`, { queue, detail, queueBox, overflow: ox, console: watch.console });
    expect(queue.ratio, `queue error line ${queue.color} on ${queue.background}`).toBeGreaterThanOrEqual(4.5);
    expect(detail.ratio, `issue error line ${detail.color} on ${detail.background}`).toBeGreaterThanOrEqual(4.5);
    expect(ox.doc).toBe(0);
  });
}

// ---------------------------------------------------------------------------
// /kubernetes lands on the Kubernetes page.

for (const { viewport, theme } of COMBOS) {
  test(`kubernetes redirect signed in ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await signedIn(browser, viewport, theme, "/now");
    await settle(page);
    watch.console.length = 0;
    watch.http.length = 0;
    await page.goto("/kubernetes");
    await page.waitForURL(/\/agent\/kubernetes$/, { timeout: 15_000 });
    await settle(page);
    await expect(page.getByTestId("app-authenticated")).toBeVisible();
    const text = (await page.locator("main").innerText()).trim();
    await shot(page, viewport, theme, "kubernetes-redirect", "signed-in", false);
    record(`kubernetes signed in ${viewport.name} ${theme}`, { url: page.url(), chars: text.length, head: text.slice(0, 160), console: watch.console, http: watch.http });
    expect(text.length, "the page is not blank").toBeGreaterThan(20);
    await expect(page.getByText(/page not found|404/i)).toHaveCount(0);
    // Without a Kubernetes connector its APIs answer 503 connector_not_configured
    // by design (the page shows "Connection needed"); the browser logs each
    // as "Failed to load resource". Any other console error, or a page error, fails.
    expect(watch.http.every((h) => /^503 \/api\/admin\/kubernetes\//.test(h)), watch.http.join(", ")).toBe(true);
    expect(watch.console.filter((c) => !c.startsWith("Failed to load resource"))).toEqual([]);
  });
}

for (const { viewport, theme } of COMBOS) {
  test(`kubernetes redirect fresh session ${viewport.name} ${theme}`, async ({ browser }) => {
    const context = await newContext(browser, viewport, theme);
    const page = await context.newPage();
    const watch = watchPage(page);
    await page.goto("/kubernetes");
    // Signed out: the sign-in screen shows, never a blank page.
    await expect(page.getByLabel("Gateway secret").or(page.getByTestId("local-login-form"))).toBeVisible({ timeout: 30_000 });
    const signIn = { url: page.url(), chars: (await page.locator("body").innerText()).trim().length };
    await shot(page, viewport, theme, "kubernetes-redirect", "fresh-session-sign-in", false);
    const beforeConsole = [...watch.console];
    await openApp(page, page.url().replace(/^https?:\/\/[^/]+/, ""));
    await page.waitForURL(/\/agent\/kubernetes$/, { timeout: 15_000 });
    await settle(page);
    const text = (await page.locator("main").innerText()).trim();
    await shot(page, viewport, theme, "kubernetes-redirect", "fresh-session-after-sign-in", false);
    record(`kubernetes fresh ${viewport.name} ${theme}`, {
      signIn,
      beforeSignInConsole: beforeConsole,
      landed: page.url(),
      chars: text.length,
      console: watch.console,
      http: watch.http,
    });
    expect(text.length, "the page is not blank").toBeGreaterThan(20);
    // The signed-out session probe answers 401 and the unconfigured Kubernetes
    // APIs 503 by design; any other answer, console error or page error fails.
    expect(watch.http.every((h) => /^401 |^503 \/api\/admin\/kubernetes\//.test(h)), watch.http.join(", ")).toBe(true);
    expect(watch.console.filter((c) => !c.startsWith("Failed to load resource"))).toEqual([]);
  });
}

// ---------------------------------------------------------------------------
// Imported findings and the probing lower bound.

test("inventory of the imported findings", async ({ browser }) => {
  const { page } = await signedIn(browser, VIEWPORTS[0], "dark");
  await settle(page);
  const items = await liveIssues(page);
  const byRule: Record<string, number> = {};
  for (const i of items) byRule[i.rule] = (byRule[i.rule] ?? 0) + 1;
  record("inventory", {
    count: items.length,
    byRule,
    imported: items.filter((i) => (IMPORTED as readonly string[]).includes(i.rule)).map((i) => ({ id: i.id, rule: i.rule, title: i.title, since_known: i.since_known })),
    probing: items.filter((i) => i.rule === "probing").map((i) => i.id),
  });
  for (const r of IMPORTED) expect(byRule[r] ?? 0, `${r} raised by the estate`).toBeGreaterThan(0);
});

for (const { viewport, theme } of COMBOS) {
  for (const rule of IMPORTED) {
    test(`imported ${rule} ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, watch } = await signedIn(browser, viewport, theme);
      await settle(page);
      const issue = (await liveIssues(page)).find((i) => i.rule === rule);
      expect(issue, `${rule} issue`).toBeTruthy();
      watch.console.length = 0;
      watch.http.length = 0;
      await page.goto(`/aws/issues/${encodeURIComponent(issue!.id)}`);
      await settle(page);
      await expect(page.locator("[data-issue-head]")).toBeVisible();
      const head = await page.locator("[data-issue-head]").innerText();
      const evidence = await page.locator("[data-evidence]").evaluateAll((els) => els.map((e) => `${e.getAttribute("data-evidence")}: ${(e.textContent ?? "").slice(0, 140)}`));
      const ox = await overflowX(page);
      const raw = await rawCodes(page);
      await shot(page, viewport, theme, `aws-issue-${rule}`, "live");
      record(`imported ${rule} ${viewport.name} ${theme}`, { id: issue!.id, head, evidence, overflow: ox, raw, console: watch.console, http: watch.http });
      expect(ox.doc).toBe(0);
      expect(raw).toEqual([]);
      // A resource the stored reads do not hold answers the topology 404
      // not_found by design, and the Impact card says it is not on the map.
      // Any other failed answer, console error or page error fails.
      if (watch.http.length > 0) {
        expect(watch.http.every((h) => h === "404 /api/admin/aws/topology"), watch.http.join(", ")).toBe(true);
        await expect(page.locator('[data-section="impact"]')).toContainText("Not in the topology yet");
      }
      expect(watch.console.filter((c) => !c.startsWith("Failed to load resource"))).toEqual([]);
    });
  }
}

for (const { viewport, theme } of COMBOS) {
  test(`probing at least fixture ${viewport.name} ${theme}`, async ({ browser }) => {
    const { page, watch } = await signedIn(browser, viewport, theme);
    await settle(page);
    const base = (await liveIssues(page)).find((i) => i.kind === "security") ?? (await liveIssues(page))[0];
    expect(base).toBeTruthy();
    await page.route(
      (u) => u.pathname === `${ISSUES_API}/${encodeURIComponent(base!.id)}` || u.pathname === `${ISSUES_API}/${base!.id}`,
      async (route) => {
        const res = await route.fetch();
        const body = (await res.json()) as { issue: Record<string, unknown> };
        body.issue = {
          ...body.issue,
          rule: "probing",
          kind: "security",
          severity: "high",
          title: "ci-deployer made a burst of denied calls",
          region: "global",
          evidence: [
            { text: "At least 1,240 denied write calls within an hour across 7 APIs: PutBucketPolicy, CreateUser, AttachRolePolicy, PutRolePolicy, CreateAccessKey, UpdateAssumeRolePolicy, PutParameter", status: "proven", source: "cloudtrail" },
            { text: "Only the newest 2,000 denied calls of the last 24 hours were read; older ones are not counted", status: "not_read", source: "cloudtrail" },
            { text: "Not every caller's denied calls were read (at most 200 callers, the busiest first); calls of the others are not counted", status: "not_read", source: "cloudtrail" },
            { text: "The caller belongs to unknown account 999988887777", status: "proven", source: "cloudtrail" },
          ],
          steps: [{ text: "Find out who uses this principal and why it tries calls it may not make; revoke its credentials if no one does" }],
        };
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto(`/aws/issues/${encodeURIComponent(base!.id)}`);
    await settle(page);
    await expect(page.locator("[data-issue-head]")).toContainText("burst of denied calls");
    await expect(page.locator("[data-evidence]").filter({ hasText: "At least 1,240" })).toBeVisible();
    const notRead = page.locator('[data-evidence="not_read"]');
    await expect(notRead).toHaveCount(2);
    const contrast = await contrastOf(page, '[data-evidence="not_read"]');
    const ox = await overflowX(page);
    const raw = await rawCodes(page);
    await shot(page, viewport, theme, "aws-issue-probing", "at-least-fixture");
    record(`probing ${viewport.name} ${theme}`, { base: base!.id, contrast, overflow: ox, raw, console: watch.console });
    expect(ox.doc).toBe(0);
    expect(raw).toEqual([]);
  });
}
