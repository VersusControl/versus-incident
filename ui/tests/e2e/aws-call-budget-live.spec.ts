// AWS daily call budget on a real server: Coverage and Changes say when the
// daily call budget holds reads, and link "Raise calls per day" to the
// calls-a-day row of Settings; a Region its own writes flood reads too busy
// and carries no such link.
//
// The stack is the harness's aws-changes.sh browser-up with a low daily call
// target (AWS_CHANGES_CALLS_PER_DAY) and a small change-feed page cap
// (AWS_CHANGES_CHANGES_PER_CYCLE): the real server binary reading tests/fakeaws
// through lib/fakeaws-front.mjs. Nothing reaches AWS. Every check of the
// populated pages compares what the page rendered with what the server sent;
// only the loading, error and empty states answer /api from the test (named
// "fixture" in their capture and result line).
//
// Captures go to HARNESS_IMAGES_DIR through capturePath; what each page
// showed goes to $HARNESS_RESULTS_DIR/aws-call-budget.jsonl.
//
// Run: E2E_AWS_CALL_BUDGET=1 harness.sh e2e oss tests/e2e/aws-call-budget-live.spec.ts
// with HARNESS_OSS_PORT set to the stack's port.
import { expect, test, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

test.skip(process.env.E2E_AWS_CALL_BUDGET !== "1", "needs the aws-changes browser stack with a low daily call budget");

const VIEWPORTS = [
  { name: "1440", width: 1440, height: 900 },
  { name: "390", width: 390, height: 844 },
] as const;
type Viewport = (typeof VIEWPORTS)[number];
const THEMES = ["dark", "light"] as const;
type Theme = (typeof THEMES)[number];
const SCALE = Number(process.env.AWS_CALL_BUDGET_SCALE || "1");
const STATE = process.env.AWS_CALL_BUDGET_STATE || "budget";

interface CoverageRow {
  source: string;
  operation?: string;
  outcome: string;
  reason: string;
  accounts: string[];
  causes?: string[];
  budget?: string;
}
interface SlowedRead {
  account: string;
  service?: string;
  region?: string;
  interval_seconds: number;
  why: string;
}
interface Coverage {
  enabled: boolean;
  summary: { accounts_total: number };
  not_read: CoverageRow[];
  capped: CoverageRow[];
  off_in_aws: CoverageRow[];
  slowed_reads?: SlowedRead[];
}
interface CostBudgetAccount {
  account: string;
  limit: number;
  used: number;
  not_counted?: number;
  reached: boolean;
  limits?: boolean;
  budget?: string;
}
interface CostBudget {
  source: string;
  limit: number;
  used: number;
  reached: boolean;
  not_counted?: number;
  accounts?: CostBudgetAccount[];
}
interface Changes {
  gaps: Array<{ account: string; region: string; reason: string; from: string; to: string }>;
  accounts: Array<{ account: string; reason?: string; complete?: boolean }>;
  sync: { first_read_pending?: boolean };
}

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

function record(entry: Record<string, unknown>) {
  const dir = harnessResultsDir();
  fs.mkdirSync(dir, { recursive: true });
  fs.appendFileSync(path.join(dir, "aws-call-budget.jsonl"), `${JSON.stringify({ at: new Date().toISOString(), ...entry })}\n`);
}

async function open(browser: Browser, viewport: Viewport, theme: Theme, url: string): Promise<{ page: Page; errors: string[] }> {
  const context = await browser.newContext({ viewport: { width: viewport.width, height: viewport.height }, deviceScaleFactor: SCALE, colorScheme: theme });
  contexts.push(context);
  await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  const page = await context.newPage();
  const errors: string[] = [];
  page.on("console", (m) => {
    if (m.type() === "error" && !(m.location()?.url ?? "").includes("/enterprise/api/sso/deployment")) errors.push(m.text().slice(0, 200));
  });
  await page.emulateMedia({ colorScheme: theme });
  await openApp(page, url);
  errors.length = 0;
  return { page, errors };
}

async function overflowX(page: Page): Promise<number> {
  // The shell clips its frame, so also measure the main scroller and anything past the right edge.
  return page.evaluate(() => {
    const m = document.querySelector("main");
    let past = 0;
    // A row that scrolls sideways on purpose (overflow-x auto) is not overflow.
    const inScroller = (el: Element) => {
      for (let p = el.parentElement; p && p !== m; p = p.parentElement) {
        const o = getComputedStyle(p).overflowX;
        if (o === "auto" || o === "scroll" || o === "hidden" || o === "clip") return true;
      }
      return false;
    };
    for (const el of Array.from(document.querySelectorAll("main *"))) {
      const r = (el as HTMLElement).getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && !inScroller(el)) past = Math.max(past, r.right - window.innerWidth);
    }
    return Math.max(document.documentElement.scrollWidth - window.innerWidth, m ? m.scrollWidth - m.clientWidth : 0, Math.round(past));
  });
}

/** Elements wider than the viewport or clipped past its right edge. */
async function overflowing(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const out: string[] = [];
    const w = window.innerWidth;
    for (const el of Array.from(document.querySelectorAll("main *"))) {
      const r = (el as HTMLElement).getBoundingClientRect();
      if (r.width > 0 && r.right > w + 1) out.push(`${el.tagName.toLowerCase()}.${(el as HTMLElement).className.toString().slice(0, 40)} right=${Math.round(r.right)}`);
    }
    return out.slice(0, 10);
  });
}

/** The whole page: grow the viewport by what the main scroller hides, then shoot. */
async function shot(page: Page, viewport: Viewport, file: string) {
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  await page.screenshot({ path: file, animations: "disabled", fullPage: true });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
}

async function api<T>(page: Page, p: string): Promise<T> {
  const res = await page.request.get(p);
  expect(res.ok(), `${p} answered ${res.status()}`).toBe(true);
  return (await res.json()) as T;
}

// The Slower reads line for reads waiting on the budget names inventory among them.
const WAITING_INVENTORY = /Waiting for the daily call budget: [^.]*\binventory\b/;

const budgetRow = (r: CoverageRow) => r.budget === "daily_call_budget" || r.budget === "daily_call_budget_floors";

for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`coverage ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, errors } = await open(browser, viewport, theme, "/aws/coverage");
      await expect(page.locator("[data-numbers]")).toBeVisible();
      const view = await api<Coverage>(page, "/api/admin/aws/coverage");
      // Open a folded Slower reads section so its lines show.
      const slowedToggle = page.locator('[data-section="slowed"] button[aria-expanded="false"]');
      if (await slowedToggle.count()) await slowedToggle.first().click();
      const rows = [...view.not_read, ...view.capped];
      const findings: string[] = [];
      const shown: Array<Record<string, unknown>> = [];
      for (const r of view.capped) {
        const li = page.locator(`[data-section="capped"] li[data-row="${r.source}"]`);
        const n = await li.count();
        let raise = 0;
        let text = "";
        for (let i = 0; i < n; i++) {
          raise += await li.nth(i).locator("[data-raise-calls]").count();
          text += `${(await li.nth(i).innerText()).replace(/\s+/g, " ")} | `;
        }
        shown.push({ source: r.source, operation: r.operation, budget: r.budget ?? "", causes: r.causes ?? [], raise, text });
        if (budgetRow(r) && raise === 0) findings.push(`capped ${r.source} has budget ${r.budget} but no Raise line`);
        if (!budgetRow(r) && raise > 0 && !view.capped.some((o) => o !== r && o.source === r.source && budgetRow(o))) {
          findings.push(`capped ${r.source} has no budget code but shows a Raise line`);
        }
      }
      const slowed = view.slowed_reads ?? [];
      const slowedText = (await page.locator('[data-section="slowed"]').count()) ? (await page.locator('[data-section="slowed"]').innerText()).replace(/\s+/g, " ") : "";
      const waiting = slowed.some((s) => s.why === "daily_call_budget" && s.service === "inventory" && s.interval_seconds === 0);
      if (waiting && !WAITING_INVENTORY.test(slowedText)) findings.push("inventory waits for the budget but the line is missing");
      if (slowed.some((s) => s.service === "health-reads") && !/health reads/i.test(slowedText)) findings.push("health-reads slowed but no Health reads line");
      if (slowedText.includes(": daily call budget reached")) findings.push("Slower reads repeats the budget on each line");
      // A row the daily call budget holds links Raise calls per day and nothing else to Settings.
      for (const r of view.capped.filter(budgetRow)) {
        const li = page.locator(`[data-section="capped"] li[data-row="${r.source}"]`).filter({ has: page.locator("a[data-raise-calls]") });
        if ((await li.getByRole("link", { name: "Budget in Settings ›" }).count()) > 0) findings.push(`capped ${r.source} shows Raise calls per day and Budget in Settings`);
      }
      const rawCodes = ["daily_call_budget", "health-reads", "too_busy", "undefined", "NaN", "[object Object]"];
      const mainText = await page.locator("main").innerText();
      for (const code of rawCodes) if (mainText.includes(code)) findings.push(`raw code "${code}" on the page`);
      const ox = await overflowX(page);
      if (ox > 1) findings.push(`page scrolls sideways by ${ox}px: ${(await overflowing(page)).join(", ")}`);
      record({
        page: "coverage", viewport: viewport.name, theme, source: "live", summary: view.summary,
        capped: shown, not_read: rows.filter((r) => r.outcome !== "capped").map((r) => `${r.source}:${r.reason}`),
        slowed, slowedText, raiseLinks: await page.locator("[data-raise-calls]").count(), overflowX: ox, findings, consoleErrors: errors,
      });
      await shot(page, viewport, capturePath("aws-coverage", viewport.name, theme, STATE));
      expect.soft(findings, findings.join("\n")).toEqual([]);
    });

    test(`changes ${viewport.name} ${theme}`, async ({ browser }) => {
      const { page, errors } = await open(browser, viewport, theme, "/aws/changes");
      await expect(page.locator("[data-warning-text], [data-summary-numbers], main h1").first()).toBeVisible();
      await page.waitForLoadState("networkidle").catch(() => {});
      const view = await api<Changes>(page, "/api/admin/aws/changes");
      const reasons = [...new Set([...view.gaps.map((g) => g.reason), ...view.accounts.filter((a) => a.reason).map((a) => `account:${a.reason}`)])];
      const budget = view.gaps.some((g) => g.reason === "daily_call_budget") || view.accounts.some((a) => a.reason === "daily_call_budget");
      const findings: string[] = [];
      const warning = page.locator("[data-warning-text]");
      const warningText = (await warning.count()) ? (await warning.first().innerText()).replace(/\s+/g, " ") : "";
      const raise = await page.locator("[data-raise-calls]").count();
      if (budget && !view.sync.first_read_pending && raise === 0) findings.push("budget gaps but no Raise line");
      if (!budget && raise > 0) findings.push("Raise line with no budget gap");
      await shot(page, viewport, capturePath("aws-changes", viewport.name, theme, STATE));
      // The popover behind the warning line lists every gap.
      let popover = "";
      const trigger = page.getByRole("button", { name: /Missing data|Data not complete/ });
      if (await trigger.count()) {
        await trigger.first().click();
        const panel = page.locator("[data-warning-popover]");
        await expect(panel).toBeVisible();
        popover = (await panel.innerText()).replace(/\s+/g, " ");
        await page.screenshot({ path: capturePath("aws-changes", viewport.name, theme, `${STATE}-gaps`), fullPage: false });
        await page.keyboard.press("Escape");
      }
      const ox = await overflowX(page);
      if (ox > 1) findings.push(`page scrolls sideways by ${ox}px: ${(await overflowing(page)).join(", ")}`);
      // global is not a Region: "in N Regions" counts only the named ones.
      const counted = /in (\d+) Regions/.exec(warningText);
      if (counted) {
        const named = new Set(view.gaps.filter((g) => g.region && g.region !== "global").map((g) => `${g.account}:${g.region}`));
        if (Number(counted[1]) > named.size) findings.push(`warning counts ${counted[1]} Regions, more than the ${named.size} named`);
      }
      if (popover.includes("collector's budget")) findings.push("popover still says the collector's budget");
      if ((popover.match(/Too many events:/g) ?? []).length > 1) findings.push("popover repeats the too-busy limit");
      record({ page: "changes", viewport: viewport.name, theme, source: "live", reasons, budget, warningText, raise, popover, overflowX: ox, findings, consoleErrors: errors });
      expect.soft(findings, findings.join("\n")).toEqual([]);
    });
  }
}

for (const viewport of VIEWPORTS) {
  test(`raise link by keyboard opens calls per day ${viewport.name}`, async ({ browser }) => {
    const { page } = await open(browser, viewport, "dark", "/aws/coverage");
    await expect(page.locator("[data-numbers]")).toBeVisible();
    const slowedToggle = page.locator('[data-section="slowed"] button[aria-expanded="false"]');
    if (await slowedToggle.count()) await slowedToggle.first().click();
    const link = page.locator("a[data-raise-calls]").first();
    test.skip((await link.count()) === 0, "no Raise line on Coverage now");
    // Walk the tab order to the link, as a keyboard user does.
    let reached = false;
    let tabs = 0;
    for (; tabs < 120 && !reached; tabs++) {
      await page.keyboard.press("Tab");
      reached = await link.evaluate((el) => el === document.activeElement);
    }
    const ring = await link.evaluate((el) => getComputedStyle(el).boxShadow);
    await link.scrollIntoViewIfNeeded();
    await page.screenshot({ path: capturePath("aws-coverage", viewport.name, "dark", `${STATE}-raise-focus`), fullPage: false });
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/aws\/settings#calls-per-day$/);
    const row = page.locator("#calls-per-day");
    await expect(row).toBeVisible();
    const inViewNow = async () => {
      const b = await row.boundingBox();
      return !!b && b.y >= 0 && b.y + b.height <= viewport.height;
    };
    // The hash scroll lands once the Settings answers render; wait for it, not for a time.
    // The row is marked for a moment when the link lands on it; wait for the mark, then for the scroll to settle.
    const marked = await expect
      .poll(() => row.evaluate((el) => el.hasAttribute("data-hash-target")), { timeout: 10_000 })
      .toBe(true)
      .then(() => true, () => false);
    const inView = await expect.poll(inViewNow, { timeout: 10_000 }).toBe(true).then(() => true, () => false);
    const markedAtShot = await row.evaluate((el) => el.hasAttribute("data-hash-target"));
    await page.screenshot({ path: capturePath("aws-settings", viewport.name, "dark", `${STATE}-calls-per-day-landed`), fullPage: false });
    const box = await row.boundingBox();
    const rowText = (await row.innerText()).replace(/\s+/g, " ");
    // Each account against its own target: a row per account when there are several, never a sum.
    const cost = await api<{ budgets: CostBudget[] }>(page, "/api/admin/aws/settings/cost");
    const callsBudget = cost.budgets.find((b) => b.source === "calls_per_day");
    const callAccounts = callsBudget?.accounts ?? [];
    const accountRows = await row.locator("[data-calls-account]").count();
    expect.soft(accountRows, "one calls-a-day row per account").toBe(callAccounts.length > 1 ? callAccounts.length : 0);
    // The card says per account what the backstop acts on, and agrees with Coverage.
    const cardFindings: string[] = [];
    const cardAccounts: Array<Record<string, unknown>> = [];
    const heldOnCard = new Set<string>();
    if (callAccounts.length > 1) {
      const sum = callAccounts.reduce((n, a) => n + a.limit, 0);
      if (rowText.includes(`of ${sum.toLocaleString("en-US")}`)) cardFindings.push(`row shows the sum ${sum}`);
      for (const a of callAccounts) {
        const el = row.locator(`[data-calls-account="${a.account}"]`);
        const warn = await el.locator('[aria-label="Budget reached"]').count();
        const floorsNote = await el.locator("[data-floors-note]").count();
        const text = (await el.innerText()).replace(/\s+/g, " ");
        const limitsNote = await el.locator("[data-limits-note]").count();
        cardAccounts.push({ account: a.account, api: a, warn, floorsNote, limitsNote, text });
        // The budget slowing reads (not reached): a muted line, no warning. Reached: the warning, no line.
        const slowing = a.limits === true && !a.reached;
        if ((limitsNote > 0) !== slowing) cardFindings.push(`${a.account} slowing line ${limitsNote > 0} but limits ${a.limits} reached ${a.reached}`);
        if (limitsNote > 0 && !text.includes("Slowing reads to stay under it")) cardFindings.push(`${a.account} slowing line wording`);
        if (a.limits) heldOnCard.add(a.account);
        if (!text.includes(`of ${a.limit.toLocaleString("en-US")}`)) cardFindings.push(`${a.account} not shown against its own target ${a.limit}`);
        if ((warn > 0) !== a.reached) cardFindings.push(`${a.account} warning ${warn > 0} but reached ${a.reached}`);
        const floors = a.budget === "daily_call_budget_floors";
        if ((floorsNote > 0) !== floors) cardFindings.push(`${a.account} floors note ${floorsNote > 0} but budget ${a.budget ?? "-"}`);
        if (floorsNote > 0 && !text.includes("Too low for health and change-feed reads")) cardFindings.push(`${a.account} floors note wording`);
        if (a.reached || floors) heldOnCard.add(a.account);
      }
    }
    const notCounted = callsBudget?.not_counted ?? 0;
    const notCountedText = (await row.locator("[data-not-counted]").allInnerTexts()).join(" | ");
    const firstRead = (n: number) => `First read: ${n.toLocaleString("en-US")} calls, not counted`;
    if (callAccounts.length > 1) {
      // Several accounts: each account's own first-read count under it, never the total.
      for (const a of callAccounts) {
        const own = (await row.locator(`[data-calls-account="${a.account}"] [data-not-counted]`).allInnerTexts()).join(" | ");
        const n = a.not_counted ?? 0;
        if (n > 0 && own !== firstRead(n)) cardFindings.push(`${a.account} first-read line "${own}" for ${n}`);
        if (n === 0 && own) cardFindings.push(`${a.account} first-read line with nothing not counted: ${own}`);
      }
      if (callAccounts.filter((a) => (a.not_counted ?? 0) > 0).length > 1 && notCountedText.includes(firstRead(notCounted))) cardFindings.push(`first-read total ${notCounted} shown`);
    } else {
      if (notCounted > 0 && notCountedText !== firstRead(notCounted)) cardFindings.push(`first-read line "${notCountedText}" for ${notCounted}`);
      if (notCounted === 0 && notCountedText) cardFindings.push(`first-read line with nothing not counted: ${notCountedText}`);
    }
    // Accounts Coverage holds on the daily call budget: capped budget rows and budget-slowed reads.
    const coverage = await api<Coverage>(page, "/api/admin/aws/coverage");
    const heldOnCoverage = new Set<string>([
      ...coverage.capped.filter(budgetRow).flatMap((r) => r.accounts),
      ...(coverage.slowed_reads ?? []).filter((s) => s.why === "daily_call_budget").map((s) => s.account),
    ]);
    const agree = [...heldOnCoverage].sort().join(",") === [...heldOnCard].sort().join(",");
    if (callAccounts.length > 1 && !agree) cardFindings.push(`Coverage holds [${[...heldOnCoverage]}] but the card [${[...heldOnCard]}]`);
    await page.screenshot({ path: capturePath("aws-settings", viewport.name, "dark", `${STATE}-calls-per-day`), fullPage: false });
    record({
      page: "raise-link", viewport: viewport.name, reached, tabs, ring, inView, marked, markedAtShot, box, rowText, ariaLabel: await page.locator("#calls-per-day").count(),
      cardAccounts, notCounted, notCountedText, heldOnCoverage: [...heldOnCoverage], heldOnCard: [...heldOnCard], cardFindings,
    });
    expect.soft(cardFindings, cardFindings.join("\n")).toEqual([]);
    expect.soft(reached, "Raise calls per day reachable by Tab").toBe(true);
    expect.soft(ring, "focus ring on the link").not.toBe("none");
    expect.soft(inView, "the calls-per-day row is in view after the link").toBe(true);
    expect.soft(marked, "the calls-per-day row is marked after the link").toBe(true);
  });
}

// The governor slowing an account's reads before the backstop holds it
// ("limits", not reached). A short stack run may not reach it, so this builds
// it from the live answers (fixture from live): one account not reached is
// marked limits in the cost answer and its reads slowed by the daily call
// budget on Coverage; every other account stays as the server sent it.
for (const viewport of VIEWPORTS) {
  test(`raise link opens a slowed account ${viewport.name} (fixture from live)`, async ({ browser }) => {
    const { page } = await open(browser, viewport, "dark", "/aws/overview");
    const live = await api<{ budgets: CostBudget[] }>(page, "/api/admin/aws/settings/cost");
    const callsLive = live.budgets.find((b) => b.source === "calls_per_day");
    const slowedAccount = callsLive?.accounts?.find((a) => !a.reached)?.account;
    test.skip(!slowedAccount, "every account is reached now");
    await page.route("**/api/admin/aws/settings/cost**", async (route) => {
      const res = await route.fetch();
      const body = (await res.json()) as { budgets: CostBudget[] } & Record<string, unknown>;
      const budgets = body.budgets.map((b) =>
        b.source !== "calls_per_day"
          ? b
          : { ...b, limits: true, accounts: (b.accounts ?? []).map((a) => (a.account === slowedAccount ? { ...a, limits: true, reached: false } : a)) },
      );
      await route.fulfill({ response: res, json: { ...body, budgets } });
    });
    await page.route("**/api/admin/aws/coverage**", async (route) => {
      const res = await route.fetch();
      const body = (await res.json()) as Coverage;
      const added: SlowedRead[] = [{ account: slowedAccount!, service: "elbv2", interval_seconds: 1200, why: "daily_call_budget" }];
      await route.fulfill({ response: res, json: { ...body, slowed_reads: [...(body.slowed_reads ?? []), ...added] } });
    });
    await page.goto("/aws/coverage");
    await expect(page.locator("[data-numbers]")).toBeVisible();
    const slowedToggle = page.locator('[data-section="slowed"] button[aria-expanded="false"]');
    if (await slowedToggle.count()) await slowedToggle.first().click();
    const link = page.locator(`[data-slowed-account="${slowedAccount}"] a[data-raise-calls]`);
    await expect(link).toHaveCount(1);
    await shot(page, viewport, capturePath("aws-coverage", viewport.name, "dark", "fixture-limits"));
    await link.focus();
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/aws\/settings#calls-per-day$/);
    const row = page.locator("#calls-per-day");
    const marked = await expect
      .poll(() => row.evaluate((el) => el.hasAttribute("data-hash-target")), { timeout: 10_000 })
      .toBe(true)
      .then(() => true, () => false);
    const mine = row.locator(`[data-calls-account="${slowedAccount}"]`);
    const note = mine.locator("[data-limits-note]");
    const noteInView = await expect
      .poll(async () => {
        const b = await note.boundingBox();
        return !!b && b.y >= 0 && b.y + b.height <= viewport.height;
      }, { timeout: 10_000 })
      .toBe(true)
      .then(() => true, () => false);
    await page.screenshot({ path: capturePath("aws-settings", viewport.name, "dark", "fixture-limits-landed"), fullPage: false });
    const findings: string[] = [];
    const accounts: Array<Record<string, unknown>> = [];
    for (const a of callsLive?.accounts ?? []) {
      const el = row.locator(`[data-calls-account="${a.account}"]`);
      const warn = await el.locator('[aria-label="Budget reached"]').count();
      const line = (await el.locator("[data-limits-note]").allInnerTexts()).join(" | ");
      accounts.push({ account: a.account, slowed: a.account === slowedAccount, liveReached: a.reached, warn, line });
      if (a.account === slowedAccount) {
        if (line !== "Slowing reads to stay under it") findings.push(`slowed account line "${line}"`);
        if (warn > 0) findings.push("slowed account shows the warning");
      } else if (a.reached) {
        if (warn === 0) findings.push(`${a.account} reached but no warning`);
        if (line) findings.push(`${a.account} reached but shows "${line}"`);
      }
    }
    if (!marked) findings.push("calls-per-day row not marked");
    if (!noteInView) findings.push("slowed account's line not in view");
    record({ page: "raise-link-limits", viewport: viewport.name, theme: "dark", source: "fixture-from-live", slowedAccount, marked, noteInView, accounts, rowText: (await row.innerText()).replace(/\s+/g, " "), findings });
    expect.soft(findings, findings.join("\n")).toEqual([]);
  });
}

// Loading, error and empty: the API answer comes from the test (fixture).
const FIXTURE_STATES = ["loading", "error", "empty"] as const;
for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`coverage states ${viewport.name} ${theme} (fixture)`, async ({ browser }) => {
      const { page } = await open(browser, viewport, theme, "/aws/overview");
      for (const state of FIXTURE_STATES) {
        await page.unroute("**/api/admin/aws/coverage**").catch(() => {});
        await page.route("**/api/admin/aws/coverage**", async (route) => {
          if (state === "loading") return; // never answered: the skeleton stays
          if (state === "error") return route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "internal" }) });
          return route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({ enabled: true, summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 }, not_read: [], capped: [], off_in_aws: [], not_gaps: { services_not_offered: 0, regions_not_enabled: 0 }, slowed_reads: [] }),
          });
        });
        await page.goto("/aws/coverage");
        if (state === "loading") await expect(page.locator("main .sk").first()).toBeVisible();
        if (state === "error") await expect(page.getByText("Couldn't load AWS Coverage")).toBeVisible({ timeout: 30_000 });
        if (state === "empty") await expect(page.locator("[data-empty]")).toBeVisible();
        const text = (await page.locator("main").innerText()).replace(/\s+/g, " ").slice(0, 400);
        const ox = await overflowX(page);
        record({ page: "coverage-state", viewport: viewport.name, theme, source: "fixture", state, text, overflowX: ox });
        await shot(page, viewport, capturePath("aws-coverage", viewport.name, theme, `fixture-${state}`));
        expect.soft(ox, `${state}: page scrolls sideways`).toBeLessThanOrEqual(1);
      }
    });
  }
}

// States the fixture stack does not reach on its own, built from the live
// answer with one change each (fixture): a capped change feed the budget's
// backstop holds (budget "daily_call_budget", not the floors), a flooded
// Region of another account with no budget code, a quiet Region's health
// reads held by the budget, and Changes gaps and an account whose reason is
// the daily call budget beside too-busy gaps.
const CAPPED_WAIT_MS = 120_000;
const HELD = "daily call budget reached; reads resume as older calls age out";
const FLOOD = "Most changes in us-east-1 are SetDesiredCapacity calls from one role (terraform-apply); its exposure and identity reads run every 15 min meanwhile";

function budgetCoverage(live: Coverage): Coverage {
  const [first, ...rest] = live.capped;
  const accounts = new Set(live.capped.flatMap((r) => r.accounts));
  const other = ["111122223333", "444455556666"].find((a) => !accounts.has(a)) ?? "444455556666";
  const held: CoverageRow[] = first
    ? [{ ...first, budget: "daily_call_budget", causes: (first.causes ?? []).map((c) => c.replace(/daily call budget too small for the health and change-feed reads alone/, HELD)) }]
    : [];
  const flooded: CoverageRow = { source: "cloudtrail", operation: "LookupEvents", outcome: "capped", reason: "capped", accounts: [other], causes: [FLOOD] };
  const owner = first?.accounts[0] ?? "111122223333";
  return {
    ...live,
    summary: { ...live.summary },
    capped: [...held, flooded, ...rest],
    slowed_reads: [...(live.slowed_reads ?? []), { account: owner, region: "eu-west-1", service: "health-reads", interval_seconds: 3600, why: "daily_call_budget" }],
  };
}

for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`coverage budget and flood ${viewport.name} ${theme} (fixture from live)`, async ({ browser }) => {
      // The fixture builds on a capped row the stack produces after its first
      // read cycles; wait for that row (up to CAPPED_WAIT_MS), then check the page.
      test.setTimeout(CAPPED_WAIT_MS + 60_000);
      const { page } = await open(browser, viewport, theme, "/aws/overview");
      await expect
        .poll(async () => (await api<Coverage>(page, "/api/admin/aws/coverage")).capped.length, {
          message: `no capped row in /api/admin/aws/coverage within ${CAPPED_WAIT_MS / 1000}s; the stack has not hit its daily call budget or change-feed page cap yet`,
          timeout: CAPPED_WAIT_MS,
        })
        .toBeGreaterThan(0);
      let sent: Coverage | undefined;
      await page.route("**/api/admin/aws/coverage**", async (route) => {
        const res = await route.fetch();
        sent = budgetCoverage((await res.json()) as Coverage);
        sent.summary = { ...sent.summary, capped: sent.capped.length } as Coverage["summary"];
        await route.fulfill({ response: res, json: sent });
      });
      await page.goto("/aws/coverage");
      await expect(page.locator("[data-numbers]")).toBeVisible();
      const slowedToggle = page.locator('[data-section="slowed"] button[aria-expanded="false"]');
      if (await slowedToggle.count()) await slowedToggle.first().click();
      const findings: string[] = [];
      const rows = page.locator('[data-section="capped"] li[data-row="cloudtrail"]');
      const texts: Array<{ text: string; raise: number }> = [];
      for (let i = 0; i < (await rows.count()); i++) {
        texts.push({ text: (await rows.nth(i).innerText()).replace(/\s+/g, " "), raise: await rows.nth(i).locator("[data-raise-calls]").count() });
      }
      const floodRow = texts.find((t) => t.text.includes(FLOOD));
      const heldRow = texts.find((t) => t.text.includes(HELD));
      if (!floodRow) findings.push("flooded row not shown");
      else if (floodRow.raise > 0) findings.push("flooded row with no budget carries a Raise line");
      if (!heldRow) findings.push("budget-held row not shown");
      else if (heldRow.raise !== 1) findings.push(`budget-held row has ${heldRow.raise} Raise lines`);
      const slowedText = (await page.locator('[data-section="slowed"]').innerText()).replace(/\s+/g, " ");
      if (!/health reads in eu-west-1/i.test(slowedText)) findings.push("no Health reads line");
      const lineTexts = await page.locator('[data-section="slowed"] [data-slowed-line]').allInnerTexts();
      for (const l of lineTexts) if ((l.match(/:/g) ?? []).length > 1) findings.push(`Slower reads line with two colons: ${l}`);
      if (!WAITING_INVENTORY.test(slowedText)) findings.push("no Inventory waiting line");
      const raiseInSlowed = await page.locator('[data-section="slowed"] [data-raise-calls]').count();
      // Every capped row: one Settings link, in the same place on each row.
      const capped = page.locator('[data-section="capped"] li[data-outcome="capped"]');
      const links: Array<{ n: number; text: string; left: number; right: number }> = [];
      for (let i = 0; i < (await capped.count()); i++) {
        const a = capped.nth(i).locator('a[href*="/aws/settings"]');
        const n = await a.count();
        const b = n ? await a.first().boundingBox() : null;
        links.push({ n, text: n ? (await a.first().innerText()).trim() : "", left: Math.round(b?.x ?? -1), right: Math.round((b?.x ?? 0) + (b?.width ?? 0)) });
      }
      for (const l of links) if (l.n !== 1) findings.push(`capped row with ${l.n} Settings links (${l.text})`);
      // Desktop: right-aligned column; phone: under the text, left-aligned.
      const edge = viewport.name === "1440" ? links.map((l) => l.right) : links.map((l) => l.left);
      if (edge.length > 1 && Math.max(...edge) - Math.min(...edge) > 2) findings.push(`Settings links move between rows: ${edge.join(", ")}`);
      for (const l of links) if (l.n === 1 && !l.text.endsWith("›")) findings.push(`Settings link without ›: ${l.text}`);
      const ox = await overflowX(page);
      if (ox > 1) findings.push(`page scrolls sideways by ${ox}px`);
      record({ page: "coverage", viewport: viewport.name, theme, source: "fixture-from-live", rows: texts, links, slowedText, raiseInSlowed, overflowX: ox, findings });
      await shot(page, viewport, capturePath("aws-coverage", viewport.name, theme, "fixture-budget-and-flood"));
      // "Budget in Settings ›" on the flooded row lands on its own budget row, Changes (real Settings page).
      if (theme === "dark") {
        const budgetLink = page.locator(`[data-section="capped"] li[data-row="cloudtrail"]`).filter({ hasText: FLOOD }).getByRole("link", { name: "Budget in Settings ›" });
        await budgetLink.focus();
        await page.keyboard.press("Enter");
        await expect(page).toHaveURL(/\/aws\/settings#budget-changes$/);
        const budgetRow = page.locator('#budget-changes[data-budget="changes"]');
        await expect(budgetRow).toBeVisible();
        const marked = await expect
          .poll(() => budgetRow.evaluate((el) => el.hasAttribute("data-hash-target")), { timeout: 10_000 })
          .toBe(true)
          .then(() => true, () => false);
        const budgetRowInView = await expect
          .poll(async () => {
            const b = await budgetRow.boundingBox();
            return !!b && b.y >= 0 && b.y + b.height <= viewport.height;
          }, { timeout: 10_000 })
          .toBe(true)
          .then(() => true, () => false);
        const budgetRowBox = await budgetRow.boundingBox();
        await page.screenshot({ path: capturePath("aws-settings", viewport.name, theme, "budget-in-settings-landing"), fullPage: false });
        record({ page: "budget-in-settings-link", viewport: viewport.name, theme, source: "live settings after fixture-from-live coverage", marked, budgetRowBox, budgetRowInView });
        if (!budgetRowInView) findings.push(`Changes budget row not in view after Budget in Settings (top ${Math.round(budgetRowBox?.y ?? -1)}, viewport ${viewport.height})`);
        if (!marked) findings.push("Changes budget row not marked after Budget in Settings");
      }
      expect.soft(findings, findings.join("\n")).toEqual([]);
    });

    test(`changes budget gaps ${viewport.name} ${theme} (fixture from live)`, async ({ browser }) => {
      const { page } = await open(browser, viewport, theme, "/aws/overview");
      await page.route("**/api/admin/aws/changes**", async (route) => {
        if (new URL(route.request().url()).pathname !== "/api/admin/aws/changes") return route.fallback();
        const res = await route.fetch();
        const live = (await res.json()) as Changes & Record<string, unknown>;
        const first = live.accounts[0]?.account;
        const gaps = live.gaps.map((g) => (g.account === first && g.reason === "too_busy" ? { ...g, reason: "daily_call_budget" } : g));
        const accounts = live.accounts.map((a) => (a.account === first ? { ...a, reason: "daily_call_budget" } : a));
        await route.fulfill({ response: res, json: { ...live, gaps, accounts } });
      });
      await page.goto("/aws/changes");
      await expect(page.locator("[data-warning-text]").first()).toBeVisible();
      const findings: string[] = [];
      const warningText = (await page.locator("[data-warning-text]").first().innerText()).replace(/\s+/g, " ");
      const raise = page.locator("[data-raise-calls]");
      if ((await raise.count()) !== 1) findings.push(`${await raise.count()} Raise lines on the warning line`);
      await shot(page, viewport, capturePath("aws-changes", viewport.name, theme, "fixture-budget-gaps"));
      await page.getByRole("button", { name: /Missing data|Data not complete/ }).first().click();
      const panel = page.locator("[data-warning-popover]");
      await expect(panel).toBeVisible();
      const popover = (await panel.innerText()).replace(/\s+/g, " ");
      if (!popover.includes("daily call budget reached")) findings.push("popover does not name the daily call budget");
      if (!popover.includes("too many events to fetch in time")) findings.push("popover lost the too-busy gaps");
      await page.screenshot({ path: capturePath("aws-changes", viewport.name, theme, "fixture-budget-gaps-popover"), animations: "disabled" });
      await page.keyboard.press("Escape");
      // The Raise link by keyboard: focus it and follow it.
      await raise.first().focus();
      const ring = await raise.first().evaluate((el) => getComputedStyle(el).boxShadow);
      await page.keyboard.press("Enter");
      await expect(page).toHaveURL(/\/aws\/settings#calls-per-day$/);
      const ox = await overflowX(page);
      record({ page: "changes", viewport: viewport.name, theme, source: "fixture-from-live", warningText, popover, ring, overflowX: ox, findings });
      expect.soft(findings, findings.join("\n")).toEqual([]);
    });
  }
}
