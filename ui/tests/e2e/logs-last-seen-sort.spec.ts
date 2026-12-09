import { expect, test, type Page, type Response } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings } from "./support/axe";

// logs-last-seen-sort.spec.ts drives the Logs list on a learned catalog larger
// than one server page (1,000 rows): the "Last seen" column and its hint, and
// Count / Last seen sorting in both directions. For each order it walks every
// server page through "Load more" and checks the whole set is in order (ties
// broken on id), complete and free of duplicates, and that the header total
// stays on screen while the new order loads. It also captures the page at
// desktop and phone widths in both themes and runs an axe scan.
//
// Seed the catalog first: `harness.sh gen catalog` (1,500 patterns), then run
// it with `harness.sh e2e ui logs-last-seen-sort`. On an empty or one-page
// catalog the sort cases skip, not pass.

type PatternRow = { id: string; count: number; last_seen?: string };
type PatternsBody = { patterns: PatternRow[]; total: number; offset: number; next_offset: number | null };
type SortKey = "count" | "last_seen";
type Dir = "asc" | "desc";

const SERVER_PAGE = 1000;
const PHONE = { width: 390, height: 844 };

function isPatternsPage(r: Response, want: { sort: SortKey; dir: Dir; more: boolean }): boolean {
  const u = new URL(r.url());
  if (u.pathname !== "/api/agent/patterns" || r.request().method() !== "GET" || r.status() !== 200) return false;
  const sort = u.searchParams.get("sort") ?? "count";
  const dir = u.searchParams.get("dir") ?? "desc";
  const more = Number(u.searchParams.get("offset") ?? "0") > 0;
  return sort === want.sort && dir === want.dir && more === want.more;
}

function keyOf(row: PatternRow, key: SortKey): number {
  if (key === "count") return row.count;
  const t = row.last_seen ? Date.parse(row.last_seen) : NaN;
  return Number.isNaN(t) ? Number.NEGATIVE_INFINITY : t;
}

// orderProblems lists the first rows that break (key dir, id asc).
function orderProblems(rows: PatternRow[], key: SortKey, dir: Dir): string[] {
  const out: string[] = [];
  for (let i = 1; i < rows.length && out.length < 5; i++) {
    const a = keyOf(rows[i - 1], key);
    const b = keyOf(rows[i], key);
    const keyOk = dir === "desc" ? a >= b : a <= b;
    const tieOk = a !== b || rows[i - 1].id < rows[i].id;
    if (!keyOk || !tieOk) out.push(`row ${i}: ${rows[i - 1].id}(${a}) then ${rows[i].id}(${b})`);
  }
  return out;
}

async function setTheme(page: Page, theme: "dark" | "light"): Promise<void> {
  await page.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
}

async function openLogs(page: Page): Promise<PatternsBody> {
  const first = page.waitForResponse((r) => isPatternsPage(r, { sort: "count", dir: "desc", more: false }), { timeout: 30_000 });
  await openApp(page, "/agent/logs");
  return (await (await first).json()) as PatternsBody;
}

async function useFlatView(page: Page): Promise<void> {
  const flat = page.getByRole("tablist", { name: "List view" }).getByRole("tab", { name: "Flat" });
  await flat.click();
  await expect(flat).toHaveAttribute("aria-selected", "true");
}

function renderedIds(page: Page) {
  return page.locator("table.ddt tbody tr").getByRole("button", { name: /^View pattern / }).evaluateAll((els) =>
    els.map((e) => (e.getAttribute("aria-label") ?? "").replace(/^View pattern /, "")),
  );
}

function writeResult(name: string, data: unknown): void {
  const dir = path.join(harnessResultsDir(), "logs-last-seen-sort");
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, `${name}.json`), JSON.stringify(data, null, 2));
}

test.describe("Logs list — Last seen column and server sort", () => {
  test("Last seen header, hint, and cell", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    const first = await openLogs(page);
    test.skip(first.total === 0, "no learned log patterns; seed with harness.sh gen catalog");
    await useFlatView(page);
    const header = page.getByRole("columnheader", { name: /Last seen/ });
    await expect(header).toBeVisible();
    await expect(header).toHaveAttribute("aria-sort", "none");
    await expect(page.getByRole("columnheader", { name: /Count/ })).toHaveAttribute("aria-sort", "descending");
    await header.getByRole("button", { name: "About the Last seen" }).click();
    await expect(page.getByText("When the agent last matched a log line to this pattern.")).toBeVisible();
    await page.screenshot({ path: capturePath("logs-list", 1440, "dark", "last-seen-hint"), animations: "disabled" });
    await page.keyboard.press("Escape");
    // The cell shows a relative age, with the absolute time as its tooltip.
    const firstRow = page.locator("table.ddt tbody tr").filter({ has: page.getByRole("button", { name: /^View pattern / }) }).first();
    const cells = await firstRow.locator("td").allInnerTexts();
    writeResult("first-row-cells", cells);
    expect(cells.some((c) => /ago|just now|^—$/.test(c.trim()))).toBe(true);
  });

  // The page opens on Count descending; each later step is one header click
  // to an order not loaded before (a cached order is served without a request).
  const steps: { click: "Count" | "Last seen" | null; sort: SortKey; dir: Dir }[] = [
    { click: null, sort: "count", dir: "desc" },
    { click: "Count", sort: "count", dir: "asc" },
    { click: "Last seen", sort: "last_seen", dir: "desc" },
    { click: "Last seen", sort: "last_seen", dir: "asc" },
  ];

  test("every order is whole-set correct across Load more, with no duplicates", async ({ page }) => {
    test.setTimeout(180_000);
    await page.setViewportSize({ width: 1440, height: 900 });
    const first = await openLogs(page);
    test.skip(first.total <= SERVER_PAGE, `needs more than ${SERVER_PAGE} learned patterns; seed with harness.sh gen catalog`);
    const total = first.total;
    const subtitle = page.getByText(`${total.toLocaleString()} log templates learned`);
    await expect(subtitle).toBeVisible();
    await useFlatView(page);
    const evidence: Record<string, unknown> = { total };

    for (const step of steps) {
      const label = `${step.sort}-${step.dir}`;
      const header = page.getByRole("columnheader", { name: new RegExp(step.click ?? "Count") });
      let page1 = first;
      if (step.click !== null) {
        // Hold the first page of the new order so the in-between state can be checked.
        let release!: () => void;
        const gate = new Promise<void>((r) => (release = r));
        const matcher = (url: URL) =>
          url.pathname === "/api/agent/patterns" &&
          url.searchParams.get("sort") === step.sort &&
          url.searchParams.get("dir") === step.dir &&
          !url.searchParams.get("offset");
        await page.route(matcher, async (route) => {
          await gate;
          await route.continue();
        });
        const firstResp = page.waitForResponse((r) => isPatternsPage(r, { sort: step.sort, dir: step.dir, more: false }), { timeout: 30_000 });
        await header.getByRole("button", { name: new RegExp(`^${step.click}`) }).click();
        // While the new order loads, the total and the previous rows stay.
        await expect(subtitle).toBeVisible();
        expect((await renderedIds(page)).length).toBeGreaterThan(0);
        await page.screenshot({ path: capturePath("logs-list", 1440, "dark", `sorting-to-${label}`), animations: "disabled" });
        release();
        page1 = (await (await firstResp).json()) as PatternsBody;
        await page.unroute(matcher);
      }
      await expect(header).toHaveAttribute("aria-sort", step.dir === "asc" ? "ascending" : "descending");
      await expect(subtitle).toBeVisible();
      expect(page1.total).toBe(total);
      expect(page1.offset).toBe(0);

      // The first rendered rows follow the server order.
      await expect.poll(async () => (await renderedIds(page))[0]).toBe(page1.patterns[0].id);
      const shownTop = (await renderedIds(page)).slice(0, 10);
      expect(shownTop).toEqual(page1.patterns.slice(0, shownTop.length).map((p) => p.id));
      await page.screenshot({ path: capturePath("logs-list", 1440, "dark", `sorted-${label}`), animations: "disabled" });

      const rows = [...page1.patterns];
      let next = page1.next_offset;
      while (next != null) {
        const moreResp = page.waitForResponse((r) => isPatternsPage(r, { sort: step.sort, dir: step.dir, more: true }), { timeout: 30_000 });
        await page.getByTestId("pattern-load-more").getByRole("button", { name: /Load more/ }).click();
        const more = (await (await moreResp).json()) as PatternsBody;
        expect(more.offset).toBe(next);
        expect(more.total).toBe(total);
        rows.push(...more.patterns);
        next = more.next_offset;
      }
      await expect(page.getByTestId("pattern-load-more")).toHaveCount(0);
      const ids = rows.map((r) => r.id);
      const dupes = ids.filter((id, i) => ids.indexOf(id) !== i);
      const problems = orderProblems(rows, step.sort, step.dir);
      evidence[label] = {
        rows: rows.length,
        duplicates: dupes.length,
        order_problems: problems,
        first: rows.slice(0, 3),
        around_page_break: rows.slice(SERVER_PAGE - 2, SERVER_PAGE + 2),
        last: rows.slice(-3),
      };
      expect(dupes, `${label}: duplicate ids across pages`).toEqual([]);
      expect(rows.length, `${label}: every pattern once`).toBe(total);
      expect(problems, `${label}: order across pages`).toEqual([]);
      // The list footer counts each loaded row once.
      await expect(page.getByText(new RegExp(`of ${total.toLocaleString()}\\b`)).first()).toBeVisible();
    }
    writeResult("sort-walk", evidence);
  });

  for (const theme of ["dark", "light"] as const) {
    test(`desktop and phone layout, ${theme}, with axe scan`, async ({ page }) => {
      await setTheme(page, theme);
      await page.setViewportSize({ width: 1440, height: 900 });
      const first = await openLogs(page);
      test.skip(first.total === 0, "no learned log patterns; seed with harness.sh gen catalog");
      await useFlatView(page);
      await expect(page.getByRole("columnheader", { name: /Last seen/ })).toBeVisible();
      const fade = () =>
        page.locator("table.ddt").first().evaluate((t) => {
          const sc = t.parentElement as HTMLElement;
          const st = getComputedStyle(sc);
          return { overflowEnd: sc.hasAttribute("data-overflow-end"), mask: st.maskImage || st.webkitMaskImage || "none" };
        });
      const desktopFade = await fade();
      await page.mouse.move(0, 0);
      await page.screenshot({ path: capturePath("logs-list", 1440, theme, "flat"), animations: "disabled" });

      const script = axeScript();
      let findings: unknown = AXE_MISSING;
      if (script !== "") findings = await seriousAxeFindings(page);

      await page.setViewportSize(PHONE);
      await expect(page.getByRole("columnheader", { name: /Last seen/ })).toBeAttached();
      await expect.poll(async () => (await fade()).overflowEnd).toBe(true);
      const phoneFade = await fade();
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
      await page.mouse.move(0, 0);
      await page.screenshot({ path: capturePath("logs-list", 390, theme, "flat"), animations: "disabled" });
      await page.screenshot({ path: capturePath("logs-list", 390, theme, "flat-full"), fullPage: true, animations: "disabled" });
      // How the table fits: its own horizontal scroller, never the page.
      const table = await page.locator("table.ddt").first().evaluate((t) => {
        const scroller = t.parentElement;
        const h = t.querySelector("thead th:nth-last-child(3)") as HTMLElement | null;
        return {
          tableWidth: t.scrollWidth,
          scrollerWidth: scroller?.clientWidth ?? 0,
          scrollerOverflowX: scroller ? getComputedStyle(scroller).overflowX : "",
          lastSeenHeaderLeft: h ? Math.round(h.getBoundingClientRect().left) : -1,
        };
      });
      // Scrolled to the end, the right-edge cue goes away.
      await page.locator("table.ddt").first().evaluate((t) => (t.parentElement as HTMLElement).scrollTo({ left: 10_000 }));
      await expect.poll(async () => (await fade()).overflowEnd).toBe(false);
      await page.screenshot({ path: capturePath("logs-list", 390, theme, "flat-scrolled-end"), animations: "disabled" });
      writeResult(`layout-${theme}`, { pageOverflowPx: overflow, table, desktopFade, phoneFade, axe: findings });
      expect(desktopFade, "no fade at 1440").toEqual({ overflowEnd: false, mask: "none" });
      expect(phoneFade.overflowEnd, "fade cue at 390").toBe(true);
      expect(phoneFade.mask, "fade mask at 390").not.toBe("none");
      expect(overflow, "the phone page never scrolls sideways").toBeLessThanOrEqual(0);
      test.skip(script === "", AXE_MISSING);
      expect(findings, "serious/critical axe findings on the Logs page").toEqual([]);
    });
  }
});
