// AWS Settings / Collection cost: the read plan in "Calls by source" on a
// real server. The Total cell carries a muted "projected N/day" line while an
// account is in its first day; a "Read plan" column lists only the slowed
// reads ("quiet reads ×4 · inventory ×8") with a muted reason under them, and
// shows only when some account is slowed or has a known reason. An account
// with a plan and no calls yet still gets a row of zeros. An empty or missing
// `plans` draws the table as before.
//
// The stack is the harness's aws-changes.sh browser-up with
// AWS_CHANGES_ACCOUNTS=estate: the real server binary (harness_awsendpoint
// build, file storage) reading the four fakeaws estate accounts. Nothing
// reaches AWS.
//
// Two kinds of capture:
//   - live: the cost answer passes through unchanged (state "live-start"
//     right after boot, "live-planned" once the scheduler has planned);
//   - fixture: the real cost answer with its `plans` (and, for "no-rows",
//     one account's call rows) replaced, so the slowed, over-target and
//     first-day states the small fake estate does not reach are drawn
//     deterministically. Their state names end in "-fixture".
// Every capture is taken after the state it shows is asserted, into the run's
// HARNESS_IMAGES_DIR through capturePath, at 2x. What the page drew (cells,
// contrast of the muted lines, overflow, header) goes to
// $HARNESS_RESULTS_DIR/aws-collection-cost-plan.jsonl.
//
// Env: E2E_AWS_COST_PLAN=1 (required), AWS_COST_PLAN_WAIT_S (how long
// "live-planned" waits for the first plan, default 300).
import { expect, test, type Browser, type BrowserContext, type Page, type Route } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

test.skip(process.env.E2E_AWS_COST_PLAN !== "1", "needs the estate browser stack (aws-changes.sh browser-up with AWS_CHANGES_ACCOUNTS=estate)");

const VIEWPORTS = [
  { name: "desktop", width: 1440, height: 900 },
  { name: "mobile", width: 390, height: 844 },
] as const;
type Viewport = (typeof VIEWPORTS)[number];
const THEMES = ["light", "dark"] as const;
type Theme = (typeof THEMES)[number];
const COST_PATH = "/api/admin/aws/settings/cost";
const WAIT_S = Number(process.env.AWS_COST_PLAN_WAIT_S || "300");

interface Row {
  account: string;
  source: string;
  calls: number;
  metered: number;
}
interface Plan {
  account: string;
  plan?: { quiet?: number; healthy_target_groups?: number; rotation?: number; inventory?: number } | null;
  projected_calls_per_day?: number;
  target?: number;
  reason?: string;
  first_day?: boolean;
  observed_seconds?: number;
}
interface Cost {
  enabled: boolean;
  by_account_source: Row[];
  plans?: Plan[] | null;
  [k: string]: unknown;
}

const REASON: Record<string, string> = {
  within_target: "Within the daily target",
  daily_target: "Slowed to fit the daily target",
  held: "Kept slowed until well under the target",
  over_target: "Over the target at the most slowed plan",
  ledger_over_target: "Last 24 hours over the target",
  measuring: "Measuring reads",
};
const LABEL: Array<[keyof NonNullable<Plan["plan"]>, string]> = [
  ["quiet", "quiet reads"],
  ["healthy_target_groups", "healthy target groups"],
  ["rotation", "rotation"],
  ["inventory", "inventory"],
];
const num = (n: number) => n.toLocaleString("en-US");
const slowedText = (p?: Plan) =>
  LABEL.flatMap(([k, label]) => {
    const f = p?.plan?.[k];
    return typeof f === "number" && f > 1 ? [`${label} ×${num(f)}`] : [];
  }).join(" · ");
const NORMAL = { quiet: 1, healthy_target_groups: 1, rotation: 1, inventory: 1 };

const accountsOf = (c: Cost) => [...new Set(c.by_account_source.map((r) => r.account))].sort();

type Transform = (live: Cost) => Cost;

// The fixture states, each built on the live answer's own accounts.
const FIXTURES: Record<string, Transform> = {
  // Right after start: the key is present and empty.
  "start-empty-fixture": (c) => ({ ...c, plans: [] }),
  // Day 1, nothing slowed: projected lines, a "within" reason, no slowed reads.
  "first-day-within-fixture": (c) => {
    const projected = [12242, 8410, 19999, 2400];
    return {
      ...c,
      plans: accountsOf(c).map((account, i) => ({
        account, plan: { ...NORMAL }, projected_calls_per_day: projected[i % projected.length], target: 20000,
        reason: "within_target", first_day: true, observed_seconds: 3600 + i * 60,
      })),
    };
  },
  // Slowed to fit: quiet ×4 and inventory ×8 on one account; held, measuring and normal on the others.
  "slowed-fixture": (c) => {
    const a = accountsOf(c);
    const plans: Plan[] = [
      { account: a[0], plan: { quiet: 4, healthy_target_groups: 1, rotation: 1, inventory: 8 }, projected_calls_per_day: 19800, target: 20000, reason: "daily_target", first_day: true, observed_seconds: 7200 },
      { account: a[1], plan: { quiet: 2, healthy_target_groups: 1, rotation: 1, inventory: 1 }, projected_calls_per_day: 15020, target: 20000, reason: "held", first_day: false, observed_seconds: 172800 },
    ];
    if (a[2]) plans.push({ account: a[2], plan: { ...NORMAL }, projected_calls_per_day: 4100, target: 20000, reason: "within_target", first_day: false, observed_seconds: 172800 });
    if (a[3]) plans.push({ account: a[3], plan: { ...NORMAL }, projected_calls_per_day: 0, target: 20000, reason: "measuring", first_day: true, observed_seconds: 120 });
    return { ...c, plans };
  },
  // No plan fits: the most slowed plan runs, and one account's last 24 hours are over.
  "over-target-fixture": (c) => {
    const a = accountsOf(c);
    const plans: Plan[] = [
      { account: a[0], plan: { quiet: 4, healthy_target_groups: 2, rotation: 4, inventory: 8 }, projected_calls_per_day: 1234567, target: 20000, reason: "over_target", first_day: true, observed_seconds: 5400 },
      { account: a[1], plan: { ...NORMAL }, projected_calls_per_day: 18000, target: 20000, reason: "ledger_over_target", first_day: false, observed_seconds: 172800 },
    ];
    return { ...c, plans };
  },
  // An account with a plan and no call rows yet: a row of zeros.
  "no-rows-fixture": (c) => {
    const a = accountsOf(c);
    const quiet = a[a.length - 1];
    return {
      ...c,
      by_account_source: c.by_account_source.filter((r) => r.account !== quiet),
      plans: [{ account: quiet, plan: { ...NORMAL }, projected_calls_per_day: 0, target: 20000, reason: "measuring", first_day: true, observed_seconds: 30 }],
    };
  },
};

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

function record(data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-collection-cost-plan.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ at: new Date().toISOString(), ...data }) + "\n");
}

interface Opened {
  page: Page;
  errors: string[];
  served: () => Cost | undefined;
}

async function open(browser: Browser, viewport: Viewport, theme: Theme, transform?: Transform): Promise<Opened> {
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
    // The community build answers the Enterprise deployment probe with an error; that is not this card's.
    if (m.type() === "error" && !(m.location()?.url ?? "").includes("/enterprise/api/sso/deployment") && !/\((Unauthorized)\)$/.test(m.text())) {
      errors.push(m.text().slice(0, 200));
    }
  });
  page.on("response", (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith("/api/admin/aws/") && r.status() >= 400) errors.push(`${r.status()} ${u.pathname}`);
  });
  let last: Cost | undefined;
  await page.route(`**${COST_PATH}`, async (route: Route) => {
    try {
      const res = await route.fetch();
      const live = (await res.json()) as Cost;
      last = transform ? transform(live) : live;
      await route.fulfill({ response: res, body: JSON.stringify(last), headers: { ...res.headers(), "content-type": "application/json" } });
    } catch (e) {
      // A probe page closed while its own request was in flight; nothing reads that answer.
      if (page.isClosed()) return;
      throw e;
    }
  });
  await openApp(page, "/aws/settings");
  await page.goto("/aws/settings");
  return { page, errors, served: () => last };
}

/** The live cost answer, read through the signed-in page. */
async function liveCost(page: Page): Promise<Cost> {
  const r = await page.request.get(COST_PATH);
  expect(r.status(), "cost answer").toBe(200);
  return (await r.json()) as Cost;
}

async function settle(page: Page) {
  await page.waitForLoadState("networkidle").catch(() => {});
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  await expect(page.locator("[data-collection-cost] [aria-busy='true'], [data-collection-cost] [data-loading]")).toHaveCount(0);
}

/** Text contrast inside `scope` for the given selectors: ratio, colours, size. */
async function contrast(page: Page, selectors: string[]) {
  return page.evaluate((sels) => {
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
    const bgOf = (el: Element) => {
      const chain: Element[] = [];
      for (let e: Element | null = el; e; e = e.parentElement) chain.push(e);
      let bg = [255, 255, 255, 1];
      for (const e of chain.reverse()) {
        const p = parse(getComputedStyle(e).backgroundColor);
        if (p && p[3] > 0) bg = over(p, bg);
      }
      return bg;
    };
    const out: Array<{ sel: string; text: string; ratio: number; color: string; bg: string; px: number }> = [];
    for (const sel of sels) {
      for (const el of document.querySelectorAll(sel)) {
        const box = el.getBoundingClientRect();
        if (box.width === 0 || box.height === 0) continue;
        const st = getComputedStyle(el);
        const fg0 = parse(st.color);
        if (!fg0) continue;
        const bg = bgOf(el);
        const fg = over(fg0, bg);
        const l1 = lum(fg);
        const l2 = lum(bg);
        out.push({
          sel,
          text: (el.textContent ?? "").trim().slice(0, 60),
          ratio: Math.round(((Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05)) * 100) / 100,
          color: st.color,
          bg: `rgb(${bg.slice(0, 3).map(Math.round).join(",")})`,
          px: parseFloat(st.fontSize),
        });
      }
    }
    return out;
  }, selectors);
}

/** Layout facts of the table: page overflow, cells past the card, header alignment, line boxes of the plan text. */
async function layout(page: Page) {
  return page.evaluate(() => {
    const card = document.querySelector("[data-collection-cost]")!.getBoundingClientRect();
    const table = document.querySelector("[data-by-source]");
    const scroller = table?.parentElement;
    const heads = [...(table?.querySelectorAll("thead th") ?? [])].map((th) => ({
      text: (th.textContent ?? "").trim(),
      align: getComputedStyle(th).textAlign,
      left: Math.round(th.getBoundingClientRect().left),
      right: Math.round(th.getBoundingClientRect().right),
    }));
    const planHead = [...(table?.querySelectorAll("thead th") ?? [])].find((th) => (th.textContent ?? "").trim() === "Read plan");
    const drawn = (e: Element) => {
      const r = e.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    };
    // The plan as drawn: the Read plan cell from 640 px, the row under the account below it.
    const planBoxes = [...document.querySelectorAll("[data-plan], [data-plan-under] td > div")].filter(drawn);
    const sc = scroller?.getBoundingClientRect();
    const planCells = planBoxes.map((box) => {
      const r = box.getBoundingClientRect();
      const items = [...box.querySelectorAll("span.whitespace-nowrap")];
      return {
        where: box.matches("[data-plan]") ? "column" : "under",
        left: Math.round(r.left),
        width: Math.round(r.width),
        height: Math.round(r.height),
        text: (box.textContent ?? "").trim().slice(0, 120),
        // An item ("inventory ×8 ·") drawn on more than one line box was broken inside.
        brokenItems: items.filter((i) => i.getClientRects().length > 1).map((i) => i.textContent ?? ""),
        // A line that starts with the separator.
        dotLeads: items.some((i) => (i.textContent ?? "").trim().startsWith("·")),
        // The row under the account must be readable without scrolling the table.
        inView: sc ? r.left >= sc.left - 1 && r.right <= sc.right + 1 : true,
      };
    });
    // A cell's text that runs past its own cell (clipped or overlapping the next column).
    const spill: string[] = [];
    for (const td of table?.querySelectorAll("td") ?? []) {
      const r = td.getBoundingClientRect();
      for (const s of td.querySelectorAll("span")) {
        const b = s.getBoundingClientRect();
        if (b.width > 0 && (b.right > r.right + 1 || b.left < r.left - 1)) spill.push((s.textContent ?? "").slice(0, 60));
      }
    }
    return {
      pageOverflow: document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
      cardWidth: Math.round(card.width),
      tableWidth: Math.round(table?.getBoundingClientRect().width ?? 0),
      tableScrolls: scroller ? scroller.scrollWidth > scroller.clientWidth + 1 : false,
      heads,
      planHeadLeft: planHead ? Math.round(planHead.getBoundingClientRect().left) : null,
      planCells,
      spill,
    };
  });
}

/** The card alone, with the viewport grown so the whole card is drawn (the main area scrolls). */
async function shot(page: Page, viewport: Viewport, theme: Theme, state: string, scrollTable = false) {
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height + extra });
  const card = page.locator("[data-collection-cost]");
  const file = capturePath("aws-settings-cost-plan", viewport.name, theme, state);
  await card.screenshot({ path: file, animations: "disabled" });
  let scrolled: string | undefined;
  if (scrollTable) {
    // On a phone the table scrolls sideways; the second capture shows its right end (Total and Read plan).
    const moved = await page.evaluate(() => {
      const s = document.querySelector("[data-by-source]")?.parentElement;
      if (!s || s.scrollWidth <= s.clientWidth + 1) return false;
      s.scrollLeft = s.scrollWidth;
      return true;
    });
    if (moved) {
      scrolled = capturePath("aws-settings-cost-plan", viewport.name, theme, `${state}-scrolled`);
      await page.locator("[data-by-source]").locator("..").screenshot({ path: scrolled, animations: "disabled" });
    }
  }
  if (extra > 0) await page.setViewportSize({ width: viewport.width, height: viewport.height });
  return { file, scrolled };
}

/** What the plan helpers say the table must draw for this answer. */
function expected(c: Cost) {
  const plans = Array.isArray(c.plans) ? c.plans : [];
  const accounts = [...new Set([...c.by_account_source.map((r) => r.account), ...plans.map((p) => p.account)])];
  const planOf = (a: string) => plans.find((p) => p.account === a);
  const showPlan = accounts.some((a) => slowedText(planOf(a)) !== "" || (planOf(a)?.reason ?? "") in REASON);
  return { plans, accounts, planOf, showPlan };
}

/** The table matches the answer the page was served, row by row. */
async function assertTable(page: Page, served: Cost) {
  const { accounts, planOf, showPlan } = expected(served);
  const table = page.locator("[data-by-source]");
  await expect(table).toBeVisible();
  // Below 640 px the plan moves out of its column into a row under the account.
  const phone = (page.viewportSize()?.width ?? 1440) < 640;
  const head = table.locator("thead th", { hasText: /^Read plan$/ });
  await expect(head).toHaveCount(showPlan ? 1 : 0);
  if (showPlan) {
    if (phone) await expect(head).toBeHidden();
    else await expect(head).toBeVisible();
  }
  await expect(table.locator("tbody tr[data-account]")).toHaveCount(accounts.length);
  for (const a of accounts) {
    const row = table.locator(`tr[data-account="${a}"]`);
    await expect(row).toHaveCount(1);
    const p = planOf(a);
    const projected = row.locator("[data-projected]");
    // A plan still measuring its reads, or one projecting zero, has no projected line.
    if (p?.first_day && p.reason !== "measuring" && typeof p.projected_calls_per_day === "number" && p.projected_calls_per_day > 0) {
      await expect(projected).toHaveText(`projected ${num(p.projected_calls_per_day)}/day`);
    } else {
      await expect(projected).toHaveCount(0);
    }
    const under = table.locator(`tr[data-plan-under="${a}"]`);
    if (!showPlan) {
      await expect(row.locator("[data-plan]")).toHaveCount(0);
      await expect(under).toHaveCount(0);
      continue;
    }
    const slowed = slowedText(p);
    if (slowed) await expect(row.locator("[data-plan-slowed]")).toHaveText(slowed);
    else await expect(row.locator("[data-plan-slowed]")).toHaveCount(0);
    const reason = p?.reason && p.reason in REASON ? REASON[p.reason] : null;
    if (reason) await expect(row.locator("[data-plan-reason]")).toHaveText(reason);
    else await expect(row.locator("[data-plan-reason]")).toHaveCount(0);
    if (!slowed && !reason) {
      await expect(under).toHaveCount(0);
    } else if (phone) {
      // The column cell is hidden; the row under the account shows the same words.
      await expect(row.locator("[data-plan]")).toBeHidden();
      await expect(under).toBeVisible();
      await expect(under).toHaveText(`${slowed}${reason ?? ""}`);
    } else {
      await expect(row.locator("[data-plan]")).toBeVisible();
      await expect(under).toBeHidden();
    }
  }
}

async function checkAndShoot(o: Opened, viewport: Viewport, theme: Theme, state: string, kind: "live" | "fixture", extra: (page: Page, served: Cost) => Promise<void> = async () => {}) {
  const { page, errors } = o;
  await expect(page.locator("[data-collection-cost]")).toBeVisible({ timeout: 30_000 });
  await expect(page.locator("[data-by-source]")).toBeVisible({ timeout: 30_000 });
  await settle(page);
  const served = o.served();
  expect(served, "the page read the cost answer").toBeTruthy();
  await assertTable(page, served!);
  await extra(page, served!);
  const muted = await contrast(page, ["[data-projected]", "[data-plan-reason]", "[data-plan-slowed]", "[data-plan-under] span.block", "[data-by-source] thead th"]);
  const lay = await layout(page);
  const { file, scrolled } = await shot(page, viewport, theme, state, viewport.name === "mobile");
  record({
    state, kind, viewport: viewport.name, theme, file, scrolled,
    plans: served!.plans ?? "missing", rows: served!.by_account_source.length,
    contrast: muted, layout: lay, errors: [...errors],
  });
  expect(errors, "no page, console or AWS API errors").toEqual([]);
  expect(lay.pageOverflow, "the page itself does not scroll sideways").toBe(false);
  expect(lay.spill, "no cell text runs past its cell").toEqual([]);
  expect(lay.planCells.flatMap((c) => c.brokenItems), "no slowed read is broken inside").toEqual([]);
  expect(lay.planCells.filter((c) => c.dotLeads), "no line starts with the separator").toEqual([]);
  expect(lay.planCells.filter((c) => !c.inView), "the plan is readable without scrolling the table").toEqual([]);
  // AA for normal text: the muted lines must stay readable in both themes.
  const low = muted.filter((m) => m.ratio < 4.5);
  expect(low, "muted text meets 4.5:1").toEqual([]);
}

// ---------------------------------------------------------------------------
// Live: right after start, then once the scheduler has planned.
// ---------------------------------------------------------------------------

test.describe("live", () => {
  test("live-start: the answer as served right after boot", async ({ browser }) => {
    test.setTimeout(240_000);
    // Wait only for call rows (the table); the plans are whatever the server holds by then.
    const probe = await open(browser, VIEWPORTS[0], "light");
    await expect.poll(async () => (await liveCost(probe.page)).by_account_source.length, { timeout: 180_000, intervals: [2_000] }).toBeGreaterThan(0);
    const first = await liveCost(probe.page);
    record({ state: "live-start", probe: true, plans: first.plans ?? "missing", rows: first.by_account_source.length });
    await probe.page.unrouteAll({ behavior: "ignoreErrors" });
    await probe.page.context().close();
    for (const viewport of VIEWPORTS) {
      for (const theme of THEMES) {
        const o = await open(browser, viewport, theme);
        await checkAndShoot(o, viewport, theme, "live-start", "live");
        await o.page.unrouteAll({ behavior: "ignoreErrors" });
    await o.page.context().close();
      }
    }
  });

  test("live-planned: the answer once the scheduler has planned past measuring", async ({ browser }) => {
    test.setTimeout((WAIT_S + 180) * 1000);
    const probe = await open(browser, VIEWPORTS[0], "light");
    // A plan is there from the first pass ("measuring"); wait for one that every unit's run decided.
    await expect
      .poll(async () => ((await liveCost(probe.page)).plans ?? []).filter((p) => p.reason && p.reason !== "measuring").length, {
        message: "a plan past measuring",
        timeout: WAIT_S * 1000,
        intervals: [5_000],
      })
      .toBeGreaterThan(0);
    record({ state: "live-planned", probe: true, plans: (await liveCost(probe.page)).plans });
    await probe.page.unrouteAll({ behavior: "ignoreErrors" });
    await probe.page.context().close();
    for (const viewport of VIEWPORTS) {
      for (const theme of THEMES) {
        const o = await open(browser, viewport, theme);
        await checkAndShoot(o, viewport, theme, "live-planned", "live");
        await o.page.unrouteAll({ behavior: "ignoreErrors" });
    await o.page.context().close();
      }
    }
  });
});

// ---------------------------------------------------------------------------
// Fixture states on the live answer.
// ---------------------------------------------------------------------------

for (const [state, transform] of Object.entries(FIXTURES)) {
  test(`${state}`, async ({ browser }) => {
    test.setTimeout(300_000);
    // The fixtures name the live answer's accounts: wait until it has at least three.
    const probe = await open(browser, VIEWPORTS[0], "light");
    await expect
      .poll(async () => accountsOf(await liveCost(probe.page)).length, { message: "three accounts with calls", timeout: 120_000, intervals: [3_000] })
      .toBeGreaterThanOrEqual(3);
    await probe.page.unrouteAll({ behavior: "ignoreErrors" });
    await probe.page.context().close();
    for (const viewport of VIEWPORTS) {
      for (const theme of THEMES) {
        const o = await open(browser, viewport, theme, transform);
        await checkAndShoot(o, viewport, theme, state, "fixture", async (page, served) => {
          const { accounts } = expected(served);
          if (state === "start-empty-fixture" || state === "first-day-within-fixture") {
            await expect(page.locator("[data-plan-slowed]")).toHaveCount(0);
          }
          if (state === "start-empty-fixture") {
            await expect(page.locator("[data-projected], [data-plan], [data-plan-under]")).toHaveCount(0);
          }
          if (state === "slowed-fixture") {
            await expect(page.locator(`tr[data-account="${accounts.sort()[0]}"] [data-plan-slowed]`)).toHaveText("quiet reads ×4 · inventory ×8");
          }
          if (state === "over-target-fixture") {
            // The words sit in the column cell and in the phone row; one of them is drawn.
            await expect(page.getByText("Over the target at the most slowed plan").locator("visible=true")).toHaveCount(1);
            await expect(page.getByText("projected 1,234,567/day")).toBeVisible();
          }
          if (state === "no-rows-fixture") {
            const quiet = served.plans![0].account;
            const cells = page.locator(`tr[data-account="${quiet}"] td.font-mono`);
            const texts = (await cells.allTextContents()).map((t) => t.replace(/projected.*$/, "").trim());
            expect(texts.length, "one cell per source and the total").toBeGreaterThan(1);
            expect(texts.every((t) => t === "0"), `a row of zeros: ${texts.join(",")}`).toBe(true);
          }
        });
        await o.page.unrouteAll({ behavior: "ignoreErrors" });
    await o.page.context().close();
      }
    }
  });
}

// A null or missing `plans` (an older server) draws the table without the column.
for (const [label, transform] of [
  ["null", (c: Cost) => ({ ...c, plans: null })],
  ["missing", (c: Cost) => {
    const rest: Cost = { ...c };
    delete rest.plans;
    return rest;
  }],
] as const) {
  test(`plans ${label}: no Read plan column, no errors`, async ({ browser }) => {
    const o = await open(browser, VIEWPORTS[0], "dark", transform);
    await expect(o.page.locator("[data-by-source]")).toBeVisible({ timeout: 30_000 });
    await settle(o.page);
    await assertTable(o.page, o.served()!);
    await expect(o.page.locator("[data-projected], [data-plan], [data-plan-under]")).toHaveCount(0);
    record({ state: `plans-${label}`, kind: "fixture", errors: o.errors });
    expect(o.errors).toEqual([]);
  });
}

// The phone layout switches at 640 px: one pixel below, the plan is a row under
// the account; at 640 the Read plan column is back. Asserted, not captured.
for (const width of [639, 640]) {
  test(`breakpoint ${width}px: plan ${width < 640 ? "under the account" : "in its column"}`, async ({ browser }) => {
    test.setTimeout(120_000);
    const o = await open(browser, { name: "desktop", width, height: 900 } as unknown as Viewport, "light", FIXTURES["over-target-fixture"]);
    await expect(o.page.locator("[data-by-source]")).toBeVisible({ timeout: 30_000 });
    await settle(o.page);
    await assertTable(o.page, o.served()!);
    const lay = await layout(o.page);
    record({ state: `breakpoint-${width}`, kind: "fixture", layout: lay, errors: o.errors });
    expect(lay.planCells.length, "the plan is drawn").toBeGreaterThan(0);
    expect(lay.planCells.every((c) => c.where === (width < 640 ? "under" : "column"))).toBe(true);
    expect(lay.planCells.flatMap((c) => c.brokenItems)).toEqual([]);
    expect(o.errors).toEqual([]);
  });
}
