// AWS Coverage: the per-Region line on each Off in AWS row ("Off in 16 of 18
// Regions · on in ap-southeast-1, ap-southeast-5", "+N more" / "Show fewer"),
// the folded "Slower reads" section grouped by account, Region names that
// never break at a hyphen (Coverage and the Issues page's Not assessed list),
// and the issue page naming CloudTrail and EKS upgrade insights evidence.
// Desktop and phone width, light and dark, at 2x.
//
// Deterministic intercepted UI evidence: run with E2E_UI_FIXTURES=1, which
// makes playwright.config.ts start the Vite dev server; every /api call is
// answered here from AWS_COVERAGE_REPLAY_DIR, a folder built from exported
// API answers with fake account IDs (coverage.json, coverage-<id>.json,
// coverage-legacy.json, coverage-noslow.json, settings.json,
// issues-open.json, issue/<id>.json). The spec skips without that folder.
//
// Captures go to HARNESS_IMAGES_DIR through capturePath; what the page showed
// goes to $HARNESS_RESULTS_DIR/aws-coverage-regions.jsonl.
import { expect, test, type Browser, type BrowserContext, type Locator, type Page, type Route } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { capturePath, harnessResultsDir } from "./support/capture";

const REPLAY = (process.env.AWS_COVERAGE_REPLAY_DIR ?? "").trim();
test.skip(process.env.E2E_UI_FIXTURES !== "1", "needs E2E_UI_FIXTURES=1 (the Vite dev server with intercepted answers)");
test.skip(REPLAY === "" || !fs.existsSync(path.join(REPLAY, "coverage.json")), "needs AWS_COVERAGE_REPLAY_DIR with coverage.json");

const VIEWPORTS = [
  { name: "1440", width: 1440, height: 900 },
  { name: "390", width: 390, height: 844 },
] as const;
type Viewport = (typeof VIEWPORTS)[number];
const THEMES = ["light", "dark"] as const;
type Theme = (typeof THEMES)[number];
const SECRET = "qa-coverage-regions-secret";
const COOKIE = "versus_gateway_session=coverage-regions-session";

type Variant = "main" | "legacy" | "noslow";
interface Row {
  source: string;
  operation?: string;
  accounts: string[];
  off_in?: string[];
  on_in?: string[];
  regions?: number;
}
interface Coverage {
  off_in_aws: Row[];
  slowed_reads?: Array<{ account: string; region?: string; why: string }>;
  regions: string[];
}

function load<T>(name: string): T | undefined {
  if (!REPLAY) return undefined;
  const file = path.join(REPLAY, name);
  return fs.existsSync(file) ? (JSON.parse(fs.readFileSync(file, "utf8")) as T) : undefined;
}

const COVERAGE = load<Coverage>("coverage.json");
const SETTINGS = load<{ accounts: Array<{ account_id: string; display_name: string }> }>("settings.json");
const ISSUES = load<Record<string, unknown>>("issues-open.json");
const ISSUE_PAGES = new Map<string, { issue: { id: string; rule: string; evidence?: Array<{ source?: string }> } }>();
if (REPLAY && fs.existsSync(path.join(REPLAY, "issue"))) {
  for (const f of fs.readdirSync(path.join(REPLAY, "issue"))) {
    const d = JSON.parse(fs.readFileSync(path.join(REPLAY, "issue", f), "utf8"));
    ISSUE_PAGES.set(d.issue.id, d);
  }
}
const ACCOUNTS = SETTINGS?.accounts ?? [];
const issueWith = (source: string) => [...ISSUE_PAGES.values()].find((d) => (d.issue.evidence ?? []).some((e) => e.source === source));

async function json(route: Route, value: unknown, status = 200) {
  await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(value) });
}

async function installApi(page: Page, variant: Variant, unmocked: Set<string>, coverageCalls: string[]) {
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const p = url.pathname;
    if (p === "/api/auth/gateway-session" && request.method() === "POST") {
      if (request.headers()["x-gateway-secret"] !== SECRET) return json(route, { error: "unauthorized" }, 401);
      return route.fulfill({ status: 204, headers: { "Set-Cookie": `${COOKIE}; Path=/; HttpOnly; SameSite=Strict` }, body: "" });
    }
    if (p === "/api/admin/config/agent") {
      if (!request.headers().cookie?.includes(COOKIE)) return json(route, { error: "unauthorized" }, 401);
      return json(route, {});
    }
    if (p.endsWith("/deployment")) return json(route, { error: "community" }, 403);
    if (p === "/api/admin/aws/settings") return json(route, SETTINGS);
    if (p === "/api/admin/aws/coverage") {
      const account = url.searchParams.get("account") ?? "";
      coverageCalls.push(url.search);
      if (account) return json(route, load(`coverage-${account}.json`) ?? { error: "unknown account" }, load(`coverage-${account}.json`) ? 200 : 404);
      const file = variant === "legacy" ? "coverage-legacy.json" : variant === "noslow" ? "coverage-noslow.json" : "coverage.json";
      return json(route, load(file));
    }
    if (p === "/api/admin/aws/issues") {
      const state = url.searchParams.get("state") ?? "open";
      if (state !== "open") return json(route, { ...ISSUES, items: [], total: 0, next_cursor: null });
      return json(route, ISSUES);
    }
    const issue = /^\/api\/admin\/aws\/issues\/([^/]+)$/.exec(p);
    if (issue && request.method() === "GET") {
      const d = ISSUE_PAGES.get(decodeURIComponent(issue[1]));
      return d ? json(route, d) : json(route, { error: "not found" }, 404);
    }
    if (p === "/api/admin/aws/topology") return json(route, { nodes: [], edges: [] });
    if (p === "/api/admin/capabilities") return json(route, { search: false, report: false });
    if (p === "/api/admin/teams") return json(route, { teams: [] });
    if (p === "/api/admin/members") return json(route, { members: [] });
    unmocked.add(`${request.method()} ${p}`);
    return json(route, {});
  });
}

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-coverage-regions.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) + "\n");
}

async function openSignedIn(browser: Browser, viewport: Viewport, theme: Theme, url: string, variant: Variant = "main") {
  const context = await browser.newContext({
    viewport: { width: viewport.width, height: viewport.height },
    deviceScaleFactor: 2,
    colorScheme: theme,
    locale: "en-US",
    timezoneId: "UTC",
  });
  contexts.push(context);
  await context.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
  const page = await context.newPage();
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  page.on("console", (m) => {
    // The sign-in probe (401) and the community deployment answer (403) are the fixture's own.
    if (m.type() === "error" && !/^Failed to load resource: .* \((Unauthorized|Forbidden)\)$/.test(m.text())) errors.push(m.text());
  });
  const unmocked = new Set<string>();
  const coverageCalls: string[] = [];
  await installApi(page, variant, unmocked, coverageCalls);
  await page.goto(url);
  const secret = page.getByLabel("Gateway secret");
  const authed = page.getByTestId("app-authenticated");
  await expect(secret.or(authed).first()).toBeVisible();
  if (await secret.isVisible()) {
    await secret.fill(SECRET);
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
  }
  await expect(authed).toBeVisible();
  return { page, errors, unmocked, coverageCalls };
}

/** Fonts loaded and `selector` holding the same box across two frames. */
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
                  resolve(a.x === b.x && a.y === b.y && a.width === b.width && a.height === b.height);
                }),
              );
            }),
          selector,
        ),
      { timeout: 10_000 },
    )
    .toBe(true);
}

/** The whole page: grow the viewport by what the main scroller hides, then shoot. */
async function shot(page: Page, viewport: Viewport, theme: Theme, surface: string, state: string) {
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  await steady(page, "main");
  await page.screenshot({ path: capturePath(surface, viewport.width, theme, state), animations: "disabled", fullPage: true });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
}

async function crop(locator: Locator, viewport: Viewport, theme: Theme, surface: string, state: string) {
  // Grow the viewport by what the main scroller hides, so a tall element is drawn whole.
  const page = locator.page();
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  await steady(page, "main");
  await locator.screenshot({ path: capturePath(surface, viewport.width, theme, state), animations: "disabled" });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
}

async function horizontalOverflow(page: Page): Promise<boolean> {
  return page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1);
}

/** Region names drawn on more than one line box (a break inside the name). */
async function brokenRegions(page: Page): Promise<string[]> {
  return page.locator("main [data-region]").evaluateAll((els) => els.filter((e) => e.getClientRects().length > 1).map((e) => e.textContent ?? ""));
}

/** Elements inside `scope` whose box runs past their card's right edge. */
async function clipped(page: Page, scope: string): Promise<string[]> {
  return page.evaluate((sel) => {
    const out: string[] = [];
    for (const root of document.querySelectorAll(sel)) {
      const card = root.getBoundingClientRect();
      for (const el of root.querySelectorAll("p, li, span, button")) {
        const r = el.getBoundingClientRect();
        if (r.width > 0 && r.right > card.right + 1) out.push((el.textContent ?? "").slice(0, 60));
      }
    }
    return out;
  }, scope);
}

/** WCAG contrast of each matched element's text on its painted background. */
async function contrast(page: Page, selector: string): Promise<Array<{ text: string; ratio: number }>> {
  return page.locator(selector).evaluateAll((els) => {
    const parse = (c: string): [number, number, number, number] => {
      const m = c.match(/rgba?\(([^)]+)\)/);
      if (!m) return [0, 0, 0, 0];
      const parts = m[1].split(/[\s,/]+/).filter(Boolean).map(Number);
      return [parts[0], parts[1], parts[2], parts.length > 3 ? parts[3] : 1];
    };
    const over = (top: number[], under: number[]) => [0, 1, 2].map((i) => top[i] * top[3] + under[i] * (1 - top[3]));
    const background = (el: Element): number[] => {
      const layers: number[][] = [];
      for (let n: Element | null = el; n; n = n.parentElement) {
        const c = parse(getComputedStyle(n).backgroundColor);
        if (c[3] > 0) layers.push(c);
        if (c[3] >= 1) break;
      }
      let rgb = [255, 255, 255];
      for (const l of layers.reverse()) rgb = over(l, rgb);
      return rgb;
    };
    const lum = (rgb: number[]) => {
      const [r, g, b] = rgb.map((v) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    return els.map((el) => {
      const bg = background(el);
      const fg = over(parse(getComputedStyle(el).color), bg);
      const [a, b] = [lum(fg), lum(bg)].sort((x, y) => y - x);
      return { text: (el.textContent ?? "").trim().slice(0, 50), ratio: Math.round(((a + 0.05) / (b + 0.05)) * 100) / 100 };
    });
  });
}

const offRows = COVERAGE?.off_in_aws ?? [];

/** The line the page should draw for an Off in AWS row. */
function expectedLead(row: Row): string {
  const n = row.regions ?? 0;
  const on = row.on_in ?? [];
  return on.length === 0 ? `Off in all ${n} Regions` : `Off in ${n - on.length} of ${n} Regions · on in `;
}

for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`off in AWS rows name their Regions and slower reads fold ${viewport.name} ${theme}`, async ({ browser }) => {
      // The answer carries what this test is about.
      expect(offRows.some((r) => (r.on_in ?? []).length > 0 && (r.on_in ?? []).length <= 4)).toBe(true);
      expect(offRows.some((r) => (r.on_in ?? []).length > 4)).toBe(true);
      expect(offRows.some((r) => (r.on_in ?? []).length === 0 && (r.regions ?? 0) > 0)).toBe(true);
      const { page, errors, unmocked } = await openSignedIn(browser, viewport, theme, "/aws/coverage");
      const off = page.locator('[data-section="off-in-aws"]');
      await expect(off).toBeVisible();
      const lines: Record<string, string> = {};
      for (const row of offRows) {
        const li = off.locator(`li[data-row="${row.source}"]`).filter({ has: page.locator("[data-regions]") });
        await expect(li).toHaveCount(1);
        const text = (await li.locator("[data-regions]").innerText()).replace(/\s+/g, " ").trim();
        lines[`${row.source}/${row.operation ?? ""}`] = text;
        expect(text.startsWith(expectedLead(row))).toBe(true);
        // A service on in any Region is never off for the whole account.
        if ((row.on_in ?? []).length > 0) expect(text).not.toMatch(/Off in all/);
      }
      // The long on-list folds to three names and "+N more"; keyboard opens and closes it.
      const long = offRows.find((r) => (r.on_in ?? []).length > 4) as Row;
      const longLine = off.locator(`li[data-row="${long.source}"] [data-regions]`);
      const toggle = longLine.locator("[data-regions-toggle]");
      await expect(toggle).toHaveAttribute("aria-expanded", "false");
      await expect(toggle).toHaveText(`+${(long.on_in ?? []).length - 3} more`);
      await expect(longLine.locator("[data-region]")).toHaveCount(3);
      const slowed = page.locator('[data-section="slowed"]');
      const slowedToggle = slowed.getByRole("button", { name: /Slower reads/ });
      await expect(slowedToggle).toHaveAttribute("aria-expanded", "false");
      await expect(slowed.locator("[data-slowed-line]")).toHaveCount(0);
      const folded = {
        overflow: await horizontalOverflow(page),
        broken: await brokenRegions(page),
        clipped: await clipped(page, '[data-section="off-in-aws"], [data-section="slowed"]'),
        slowedTitle: (await slowedToggle.innerText()).trim(),
      };
      await shot(page, viewport, theme, "aws-coverage", "replay-regions-folded");
      await crop(off, viewport, theme, "aws-coverage-off-in-aws", "replay-folded");

      // Tab reaches the "+N more" button: walk focus from the page top.
      let reached = false;
      await page.locator("body").focus();
      for (let i = 0; i < 80 && !reached; i++) {
        await page.keyboard.press("Tab");
        reached = await toggle.evaluate((el) => el === document.activeElement);
      }
      expect(reached).toBe(true);
      await page.keyboard.press("Enter");
      await expect(toggle).toHaveAttribute("aria-expanded", "true");
      await expect(toggle).toHaveText("Show fewer");
      await expect(toggle).toBeFocused();
      await expect(longLine.locator("[data-region]")).toHaveCount((long.on_in ?? []).length);
      const openLine = (await longLine.innerText()).replace(/\s+/g, " ").trim();
      const focusRing = await toggle.evaluate((el) => getComputedStyle(el).boxShadow);
      // Tab onward reaches the Slower reads button; Enter opens it.
      let slowedReached = false;
      for (let i = 0; i < 40 && !slowedReached; i++) {
        await page.keyboard.press("Tab");
        slowedReached = await slowedToggle.evaluate((el) => el === document.activeElement);
      }
      expect(slowedReached).toBe(true);
      await page.keyboard.press("Enter");
      await expect(slowedToggle).toHaveAttribute("aria-expanded", "true");
      const slowedLines = (await slowed.locator("[data-slowed-line]").allInnerTexts()).map((t) => t.replace(/\s+/g, " ").trim());
      const slowedAccounts = await slowed.locator("[data-slowed-account] > p").allInnerTexts();
      const expanded = {
        overflow: await horizontalOverflow(page),
        broken: await brokenRegions(page),
        clipped: await clipped(page, '[data-section="off-in-aws"], [data-section="slowed"]'),
        contrast: await contrast(page, '[data-regions], [data-regions-toggle], [data-slowed-line], [data-slowed-account] > p, [data-section="slowed"] button span'),
      };
      record(`coverage ${viewport.name} ${theme}`, { lines, folded, openLine, focusRing, slowedLines, slowedAccounts, expanded, errors, unmocked: [...unmocked] });
      await shot(page, viewport, theme, "aws-coverage", "replay-regions-expanded");
      await crop(off, viewport, theme, "aws-coverage-off-in-aws", "replay-expanded");
      await crop(slowed, viewport, theme, "aws-coverage-slowed", "replay-expanded");

      // Space folds the Region list back from the keyboard too.
      await toggle.focus();
      await page.keyboard.press("Space");
      await expect(toggle).toHaveAttribute("aria-expanded", "false");
      await expect(toggle).toHaveText(`+${(long.on_in ?? []).length - 3} more`);

      expect(folded.slowedTitle).toBe(`Slower reads (${slowedLines.length})`);
      expect(slowedLines.length).toBeGreaterThan(4);
      expect(slowedAccounts).toEqual(ACCOUNTS.map((a) => a.display_name));
      expect(slowedLines).toContain("eu-west-3: quiet, read every 24 h, change poll every 20 min");
      expect(slowedLines.some((l) => /slowed to every 6 h to stay within the daily call target$/.test(l))).toBe(true);
      for (const s of [folded, expanded]) {
        expect(s.overflow).toBe(false);
        expect(s.broken).toEqual([]);
        expect(s.clipped).toEqual([]);
      }
      expect(expanded.contrast.filter((c) => c.ratio < 4.5)).toEqual([]);
      expect(errors).toEqual([]);
    });

    test(`one account in scope opens a short slower-reads list ${viewport.name} ${theme}`, async ({ browser }) => {
      const account = ACCOUNTS[1];
      const { page, errors, unmocked, coverageCalls } = await openSignedIn(browser, viewport, theme, `/aws/coverage?account=${account.account_id}`);
      const slowed = page.locator('[data-section="slowed"]');
      const slowedToggle = slowed.getByRole("button", { name: /Slower reads/ });
      await expect(slowedToggle).toHaveAttribute("aria-expanded", "true");
      const slowedLines = (await slowed.locator("[data-slowed-line]").allInnerTexts()).map((t) => t.replace(/\s+/g, " ").trim());
      const regionLines = (await page.locator("[data-regions]").allInnerTexts()).map((t) => t.replace(/\s+/g, " ").trim());
      const state = {
        coverageCalls,
        slowedLines,
        regionLines,
        overflow: await horizontalOverflow(page),
        broken: await brokenRegions(page),
        clipped: await clipped(page, '[data-section="off-in-aws"], [data-section="slowed"]'),
      };
      record(`coverage one account ${viewport.name} ${theme}`, { ...state, errors, unmocked: [...unmocked] });
      await shot(page, viewport, theme, "aws-coverage", "replay-one-account");
      await crop(slowed, viewport, theme, "aws-coverage-slowed", "replay-one-account-open");
      // Enter folds it, and the lines go.
      await slowedToggle.focus();
      await page.keyboard.press("Enter");
      await expect(slowedToggle).toHaveAttribute("aria-expanded", "false");
      await expect(slowed.locator("[data-slowed-line]")).toHaveCount(0);

      expect(coverageCalls.some((c) => c.includes(`account=${account.account_id}`))).toBe(true);
      expect(slowedLines.length).toBeLessThanOrEqual(4);
      expect(slowedLines).toContain("eu-west-3: quiet, read every 24 h, change poll every 20 min");
      expect(regionLines).toContain("Off in 16 of 18 Regions · on in ap-southeast-1, ap-southeast-5");
      expect(state.overflow).toBe(false);
      expect(state.broken).toEqual([]);
      expect(state.clipped).toEqual([]);
      expect(errors).toEqual([]);
    });

    test(`an older answer keeps the account wording and no slower reads ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, errors, unmocked } = await openSignedIn(browser, viewport, theme, "/aws/coverage", "legacy");
      const off = page.locator('[data-section="off-in-aws"]');
      await expect(off).toBeVisible();
      await expect(off.locator("li[data-outcome]").first()).toBeVisible();
      const state = {
        rows: await off.locator("li[data-outcome]").count(),
        regionLines: await page.locator("[data-regions]").count(),
        slowed: await page.locator('[data-section="slowed"]').count(),
        accountLines: await off.locator("[data-line]").allInnerTexts(),
        overflow: await horizontalOverflow(page),
      };
      record(`coverage older answer ${viewport.name} ${theme}`, { ...state, errors, unmocked: [...unmocked] });
      await shot(page, viewport, theme, "aws-coverage", "replay-older-answer");
      expect(state.rows).toBeGreaterThan(0);
      expect(state.regionLines).toBe(0);
      expect(state.slowed).toBe(0);
      expect(state.overflow).toBe(false);
      expect(errors).toEqual([]);
    });

    test(`no slower reads leaves no section ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, errors } = await openSignedIn(browser, viewport, theme, "/aws/coverage", "noslow");
      await expect(page.locator('[data-section="off-in-aws"] [data-regions]').first()).toBeVisible();
      await expect(page.locator('[data-section="not-gaps"]')).toBeVisible();
      const slowed = await page.locator('[data-section="slowed"]').count();
      record(`coverage no slower reads ${viewport.name} ${theme}`, { slowed, errors });
      if (viewport.name === "1440" && theme === "light") await shot(page, viewport, theme, "aws-coverage", "replay-no-slowed");
      expect(slowed).toBe(0);
      expect(errors).toEqual([]);
    });

    test(`issues not assessed keeps Region names whole ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, errors, unmocked } = await openSignedIn(browser, viewport, theme, "/aws/issues");
      const area = page.locator("[data-not-assessed]");
      await expect(area).toBeVisible();
      await page.locator("[data-not-assessed-toggle]").click();
      await expect(page.locator("[data-not-assessed-toggle]")).toHaveAttribute("aria-expanded", "true");
      const regions = await area.locator("[data-region]").count();
      const state = {
        regions,
        broken: await brokenRegions(page),
        rows: (await page.locator("[data-not-assessed-row]").allInnerTexts()).map((t) => t.replace(/\s+/g, " ").slice(0, 160)),
        overflow: await horizontalOverflow(page),
      };
      record(`issues ${viewport.name} ${theme}`, { ...state, errors, unmocked: [...unmocked] });
      await steady(page, "[data-not-assessed]");
      await crop(area, viewport, theme, "aws-issues-not-assessed", "replay-regions");
      expect(regions).toBeGreaterThan(4);
      expect(state.broken).toEqual([]);
      expect(state.overflow).toBe(false);
      expect(errors).toEqual([]);
    });

    for (const [source, words, surface] of [
      ["cloudtrail", "CloudTrail", "aws-issue-cloudtrail"],
      ["eks_upgrade_insight", "EKS upgrade insights", "aws-issue-eks-insight"],
    ] as const) {
      test(`issue page names ${words} evidence ${viewport.name} ${theme}`, async ({ browser }) => {
        const d = issueWith(source);
        expect(d, `an exported issue with ${source} evidence`).toBeDefined();
        const { page, errors, unmocked } = await openSignedIn(browser, viewport, theme, `/aws/issues/${encodeURIComponent(d!.issue.id)}`);
        const evidence = page.locator("[data-evidence]");
        await expect(evidence.first()).toBeVisible();
        const texts = (await evidence.allInnerTexts()).map((t) => t.replace(/\s+/g, " "));
        // The muted line under each item names its source.
        const sources = (await evidence.locator("span.min-w-0 > span:nth-child(2)").allInnerTexts()).map((t) => t.trim());
        const state = {
          rule: d!.issue.rule,
          texts,
          named: sources.filter((t) => t === words || t.startsWith(`${words}, `)).length,
          expected: (d!.issue.evidence ?? []).filter((e) => e.source === source).length,
          sources,
          rawKey: sources.some((t) => t.includes(source)),
          miscased: sources.some((t) => /Cloudtrail|Eks upgrade insight/.test(t)),
          overflow: await horizontalOverflow(page),
        };
        record(`issue ${source} ${viewport.name} ${theme}`, { ...state, errors, unmocked: [...unmocked] });
        await shot(page, viewport, theme, surface, "replay-evidence");
        expect(state.named).toBe(state.expected);
        expect(state.rawKey).toBe(false);
        expect(state.miscased).toBe(false);
        expect(state.overflow).toBe(false);
      });
    }
  }
}
