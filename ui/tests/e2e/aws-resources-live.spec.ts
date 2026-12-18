// AWS Resources page and the Overview's Resources card on a real server,
// driven like a user: filters, tag search, chips, the issue breakdown by
// mouse, touch and keyboard, sorting, paging with Back and reload, the CSV
// download, and the Overview rows, at desktop and phone width in both themes.
//
// The stack is the harness's aws-changes.sh browser-up with
// AWS_CHANGES_ACCOUNTS=estate and the fakeaws estate-hub-spoke scenario: the
// real server binary (harness_awsendpoint build, file storage) reading four
// accounts from tests/fakeaws. Nothing reaches AWS. States the small fake
// estate cannot reach (no name, long ARNs, capped issue counts, empty, a
// refused query, connector off, no accounts, partial reads, a large estate)
// answer one API read in the browser from a copy of the live answer; their
// test titles and captures say "fixture".
//
// Every capture is taken after the state it shows is asserted, into the run's
// HARNESS_IMAGES_DIR through capturePath. Findings that do not stop a test
// (contrast below WCAG AA, axe findings) go to
// $HARNESS_RESULTS_DIR/aws-resources-live.jsonl and fail the test softly.
//
// Env: E2E_AWS_RESOURCES=1 (required), AWS_RESOURCES_SCALE (default 1),
// AWS_RESOURCES_VIEWPORTS=desktop,mobile (default both; desktop alone also
// leaves out the 900 px and phone steps of the fit test).
import { expect, test, type Browser, type BrowserContext, type Locator, type Page, type Route } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";
import { axeScript, seriousAxeFindings } from "./support/axe";
import { openPageWarnings, pageWarningsButton } from "./support/pageWarnings";

const LIVE = process.env.E2E_AWS_RESOURCES === "1";
test.skip(!LIVE, "needs the estate browser stack (aws-changes.sh browser-up with AWS_CHANGES_ACCOUNTS=estate)");

const DESKTOP = { name: "desktop", width: 1440, height: 900 } as const;
const MOBILE = { name: "mobile", width: 390, height: 844 } as const;
type Viewport = typeof DESKTOP | typeof MOBILE;
const WANT = (process.env.AWS_RESOURCES_VIEWPORTS ?? "").split(",").map((v) => v.trim()).filter(Boolean);
const wanted = (vp: Viewport) => WANT.length === 0 || WANT.includes(vp.name);
const VIEWPORTS: Viewport[] = [DESKTOP, MOBILE].filter(wanted);
const THEMES = ["dark", "light"] as const;
type Theme = (typeof THEMES)[number];
const SCALE = Number(process.env.AWS_RESOURCES_SCALE || "1");
const RESOURCES_API = "/api/admin/aws/resources";
const DOTS = /[·•∙]| \. /;
const RAW = ["not_read_yet", "not_read", "first_read_in_progress", "[object Object]", "undefined", "NaN"];

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

async function open(browser: Browser, vp: Viewport, theme: Theme, url: string, opts: { touch?: boolean; downloads?: boolean } = {}): Promise<Page> {
  const context = await browser.newContext({
    viewport: { width: vp.width, height: vp.height },
    deviceScaleFactor: SCALE,
    colorScheme: theme,
    hasTouch: opts.touch,
    isMobile: opts.touch,
    acceptDownloads: opts.downloads,
  });
  contexts.push(context);
  await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  const page = await context.newPage();
  await page.emulateMedia({ colorScheme: theme });
  await openApp(page, url);
  await page.goto(url);
  return page;
}

async function api<T>(page: Page, p: string): Promise<T> {
  return page.evaluate(async (u) => {
    const r = await fetch(u, { credentials: "same-origin" });
    if (!r.ok) throw new Error(`${u}: HTTP ${r.status}`);
    return r.json();
  }, p) as Promise<T>;
}

interface Item { arn: string; id: string; name: string; type: string; type_label: string; account: string; region: string; issues: { top?: string; count: number; by_severity: Record<string, number> | null; capped: boolean } | null }
interface ListView { total: number; total_capped: boolean; total_all?: number; items: Item[]; next_cursor: string | null; facets: Record<string, unknown> & { type: { value: string; label: string; count: number | null }[]; account: { value: string; label: string; count: number | null }[]; tag_keys: { key: string; count: number }[]; tag_values?: Record<string, { value: string; count: number | null }[]> | null }; coverage: { accounts: { read: string }[]; regions: { read: string }[] } }

let estateRead = false;
/** Wait until every account and Region in the estate is read, so the list is whole. Once per run. */
async function waitEstateRead(page: Page) {
  if (estateRead) return;
  // A fresh stack's first sync can take minutes: the wait gets its own time, on top of the test's.
  test.info().setTimeout(test.info().timeout + 300_000);
  await expect
    .poll(async () => (await api<ListView>(page, `${RESOURCES_API}?limit=1`)).total_capped, { message: "every account read", timeout: 300_000, intervals: [5_000] })
    .toBe(false);
  estateRead = true;
}

async function settle(page: Page) {
  await page.waitForLoadState("networkidle").catch(() => {});
  await expect(page.locator('[aria-busy="true"], [data-loading]')).toHaveCount(0, { timeout: 30_000 });
  await page.waitForTimeout(250); // testlint:allow paint settle before a screenshot
}

async function shot(page: Page, vp: Viewport, theme: Theme, surface: string, state: string, full = true) {
  const out = capturePath(surface, vp.width, theme, state);
  if (full) {
    const extra = await page.evaluate(() => {
      const m = document.querySelector("main");
      return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
    });
    if (extra > 0) await page.setViewportSize({ width: vp.width, height: vp.height + extra });
    await page.waitForTimeout(250); // testlint:allow layout settle after the resize
    await page.screenshot({ path: out, animations: "disabled", fullPage: true });
    if (extra > 0) await page.setViewportSize({ width: vp.width, height: vp.height });
  } else {
    await page.screenshot({ path: out, animations: "disabled" });
  }
  return out;
}

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-resources-live.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) + "\n");
}

/** Visible text in main below WCAG AA (4.5:1; 3:1 for large text). */
async function contrastFailures(page: Page, scope = "main"): Promise<string[]> {
  return page.evaluate((sel) => {
    const parse = (c: string) => {
      const m = c.match(/rgba?\(([^)]+)\)/);
      if (!m) return null;
      const p = m[1].split(/[ ,/]+/).filter(Boolean).map(Number);
      return [p[0], p[1], p[2], p.length > 3 ? p[3] : 1];
    };
    const over = (t: number[], b: number[]) => [t[0] * t[3] + b[0] * (1 - t[3]), t[1] * t[3] + b[1] * (1 - t[3]), t[2] * t[3] + b[2] * (1 - t[3]), 1];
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
    const out: string[] = [];
    const seen = new Set<Element>();
    const roots = Array.from(document.querySelectorAll(sel));
    for (const root of roots) {
      const w = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
      for (let n = w.nextNode(); n; n = w.nextNode()) {
        const text = (n.textContent ?? "").trim();
        const el = n.parentElement;
        if (!text || !el || seen.has(el)) continue;
        seen.add(el);
        const st = getComputedStyle(el);
        const r = el.getBoundingClientRect();
        if (st.visibility === "hidden" || r.width === 0 || r.height === 0) continue;
        if (el.closest("[aria-hidden='true'], button:disabled, [disabled], [aria-disabled='true'], svg, .sr-only")) continue;
        let opacity = 1;
        for (let e: Element | null = el; e; e = e.parentElement) opacity *= Number(getComputedStyle(e).opacity || "1");
        const fg0 = parse(st.color);
        if (!fg0) continue;
        const bg = bgOf(el);
        const fg = over([fg0[0], fg0[1], fg0[2], fg0[3] * opacity], bg);
        const l1 = lum(fg), l2 = lum(bg);
        const ratio = (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
        const size = parseFloat(st.fontSize);
        const large = size >= 24 || (Number(st.fontWeight) >= 700 && size >= 18.66);
        if (ratio < (large ? 3 : 4.5)) out.push(`${ratio.toFixed(2)} "${text.slice(0, 40)}" ${st.color} ${size}px`);
      }
    }
    return out;
  }, scope);
}

// The router writes the URL after the click, so a controlled box turns on a moment later.
async function tick(box: Locator) {
  await box.click();
  await expect(box).toBeChecked();
}

/** Dot separators and raw wire words in the page body; the shared top bar is checked once, on its own. */
async function noDots(page: Page, where = "main") {
  const text = await page.locator(where).first().evaluate((el) => {
    const clone = el.cloneNode(true) as HTMLElement;
    clone.querySelectorAll("header").forEach((h) => h.remove());
    document.body.appendChild(clone);
    const t = clone.innerText;
    clone.remove();
    return t;
  });
  const line = text.split("\n").find((l) => DOTS.test(l));
  expect(line ?? null, `dot separator in ${where}`).toBeNull();
  const raw = RAW.filter((c) => text.includes(c));
  expect(raw, "raw wire words on screen").toEqual([]);
}

const table = (page: Page) => page.locator("[data-resource-table]");
const rows = (page: Page) => page.locator("[data-resource-table] tbody tr");

async function openResources(browser: Browser, vp: Viewport, theme: Theme, url = "/aws/resources", opts: { touch?: boolean; downloads?: boolean } = {}) {
  const page = await open(browser, vp, theme, url, opts);
  await waitEstateRead(page);
  await page.goto(url);
  await expect(table(page)).toBeVisible({ timeout: 30_000 });
  await settle(page);
  return page;
}

// ---------------------------------------------------------------- page

for (const vp of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`resources page ${vp.name} ${theme}`, async ({ browser }) => {
      const page = await openResources(browser, vp, theme);
      const view = await api<ListView>(page, `${RESOURCES_API}?limit=50`);
      const findings: string[] = [];

      if (vp === DESKTOP) {
        const aws = await page.locator('nav[aria-label="Primary"] a[href^="/aws/"]').allInnerTexts();
        const names = aws.map((t) => t.trim());
        const at = names.indexOf("Resources");
        expect(at, `AWS nav: ${names.join(" | ")}`).toBeGreaterThan(0);
        expect(names[at - 1]).toBe("Topology");
        expect(names[at + 1]).toBe("Changes");
      }
      const heads = (await page.locator("[data-resource-table] thead th").allInnerTexts()).map((t) => t.trim().toUpperCase());
      expect(heads).toEqual(["NAME", "ID", "TYPE", "ACCOUNT", "REGION", "ISSUES"]);
      await expect(page.locator('[data-resource-table] th[aria-sort="descending"]')).toContainText(/issues/i);
      await expect(page.locator("[data-count]")).toContainText(`${view.total.toLocaleString("en-US")} resources`);
      await expect(rows(page)).toHaveCount(Math.min(50, view.total));
      await expect(page.locator("[data-range]")).toHaveText(`1–${Math.min(50, view.total)} of ${view.total.toLocaleString("en-US")}`);
      for (const g of ["account", "region", "type", "vpc", "tags"]) await expect(page.locator(`[data-facet="${g}"]`)).toBeVisible();
      // "+ N more" equals the values past the first five.
      const types = view.facets.type.length;
      if (types > 5) await expect(page.locator('[data-facet="type"] [data-more]')).toHaveText(`+ ${types - 5} more types`);
      // Every checkbox has a name.
      const unnamed = await page.locator('[data-filter-card] input[type="checkbox"]').evaluateAll((els) =>
        els.filter((e) => !(e.closest("label")?.textContent ?? "").trim()).length,
      );
      expect(unnamed, "checkboxes without a label").toBe(0);
      await noDots(page);
      const contrast = await contrastFailures(page);
      if (contrast.length) findings.push(...contrast.map((c) => `contrast ${c}`));
      if (vp === DESKTOP && axeScript()) {
        const axe = await seriousAxeFindings(page, "main");
        findings.push(...axe.map((a) => `axe ${a.id}: ${a.help} ${a.nodes.map((n) => n.target).join(", ").slice(0, 200)}`));
      }
      record(`page ${vp.name} ${theme}`, { total: view.total, types, findings });
      await shot(page, vp, theme, "aws-resources", "live-page");
      expect.soft(findings, "contrast and axe").toEqual([]);
    });
  }
}

// ---------------------------------------------------------------- filters

for (const theme of THEMES) {
  test(`filters, tag search, chips and search (desktop ${theme})`, async ({ browser }) => {
    const vp = DESKTOP;
    const page = await openResources(browser, vp, theme);
    const all = await api<ListView>(page, `${RESOURCES_API}?limit=1`);

    // Type group: + N more opens every type and scrolls inside.
    const typeMore = page.locator('[data-facet="type"] [data-more]');
    await typeMore.click();
    await expect(page.locator('[data-facet="type"] [data-facet-value]')).toHaveCount(all.facets.type.length);
    await expect(page.locator('[data-facet="type"]').getByRole("button", { name: "Show less" })).toBeVisible();
    await page.locator('[data-facet="type"]').scrollIntoViewIfNeeded();
    await shot(page, vp, theme, "aws-resources", "live-type-expanded", false);
    await page.locator('[data-facet="type"]').getByRole("button", { name: "Show less" }).click();

    // Tick one type: URL, chip, "N of M".
    const t = all.facets.type[0];
    await tick(page.locator(`[data-facet="type"] [data-facet-value="${t.value}"] input`));
    await expect(page).toHaveURL(new RegExp(`[?&]type=${encodeURIComponent(t.value).replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`));
    await settle(page);
    await expect(page.locator("[data-filter-chip]")).toHaveText([t.label]);
    await expect(page.locator("[data-count]")).toHaveText(`${(t.count ?? 0).toLocaleString("en-US")} of ${all.total.toLocaleString("en-US")} resources`);
    const typeCells = await page.locator("[data-resource-table] tbody tr td:nth-child(3)").allInnerTexts();
    expect(new Set(typeCells.map((c) => c.trim()))).toEqual(new Set([t.label]));

    // Tick an account too: two chips.
    const acct = (await api<ListView>(page, `${RESOURCES_API}?limit=1&type=${encodeURIComponent(t.value)}`)).facets.account.find((a) => (a.count ?? 0) > 0)!;
    await tick(page.locator(`[data-facet="account"] [data-facet-value="${acct.value}"] input`));
    await settle(page);
    await expect(page.locator("[data-filter-chip]")).toHaveCount(2);
    await shot(page, vp, theme, "aws-resources", "live-two-chips", false);
    // Remove the type chip with its button.
    await page.getByRole("button", { name: `Remove filter ${t.label}` }).click();
    await settle(page);
    await expect(page.locator("[data-filter-chip]")).toHaveCount(1);
    await expect(page).not.toHaveURL(/[?&]type=/);
    await page.locator("[data-clear-all]").click();
    await settle(page);
    await expect(page.locator("[data-filter-chip]")).toHaveCount(0);

    // Tags: the key search counts matching keys on the server.
    const keys = all.facets.tag_keys;
    test.skip(keys.length === 0, "the estate has no tag keys");
    const key = keys[0].key;
    const part = key.slice(0, Math.min(3, key.length));
    await page.getByLabel("Search tags").fill(part);
    await expect(page.locator("[data-tag-matches]")).toBeVisible();
    const tk = await api<ListView>(page, `${RESOURCES_API}?limit=1&tag_key_q=${encodeURIComponent(part)}`);
    // The search runs once typing pauses: wait for its answer, not the line shown before it.
    await expect(page.locator("[data-tag-matches]")).toHaveText(`${(tk.facets as { tag_keys_matching?: number }).tag_keys_matching} of ${(tk.facets as { tag_keys_total?: number }).tag_keys_total} keys match`);
    const matchLine = (await page.locator("[data-tag-matches]").innerText()).trim();
    const keyName = await page.locator(`[data-tag-key="${key}"] > button`).evaluate((b) => b.getAttribute("aria-label") ?? b.textContent ?? "");
    record("tag key name", { keyName });
    expect(keyName, "tag key read with a space and a noun").toMatch(new RegExp(`^${key.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")} [\\d,]+ resources?$`));
    await page.locator(`[data-tag-key="${key}"] > button`).click();
    await expect(page.locator(`[data-tag-key="${key}"] > button`)).toHaveAttribute("aria-expanded", "true");
    await expect(page.locator(`[data-tag-values="${key}"], [data-tag-key="${key}"] [data-tag-values-state]`).first()).toBeVisible();
    await settle(page);
    await page.locator('[data-facet="tags"]').scrollIntoViewIfNeeded();
    await shot(page, vp, theme, "aws-resources", "live-tag-search", false);
    const values = page.locator(`[data-tag-values="${key}"] [data-facet-value]`);
    const valueState = await page.locator(`[data-tag-key="${key}"] [data-tag-values-state]`).count();
    record("tags", { key, matchLine, valueRows: await values.count(), valuesHidden: valueState > 0 });
    if ((await values.count()) > 0) {
      const v = (await values.first().getAttribute("data-facet-value")) ?? "";
      await tick(values.first().locator("input"));
      await settle(page);
      await expect(page).toHaveURL(/[?&]tag_value=/);
      await expect(page.locator("[data-filter-chip]").first()).toHaveText(`${key}=${v === "" ? '""' : v}`);
      // The URL survives a reload: the same chip, the key still open.
      await page.reload();
      await settle(page);
      await expect(page.locator("[data-filter-chip]").first()).toHaveText(`${key}=${v === "" ? '""' : v}`);
      await shot(page, vp, theme, "aws-resources", "live-tag-value-chip", false);
      await page.locator("[data-clear-all]").click();
      await settle(page);
    }

    // Search box: name or ID, debounced into the URL.
    const first = (await api<ListView>(page, `${RESOURCES_API}?limit=5`)).items.find((i) => i.name.length >= 4) ?? (await api<ListView>(page, `${RESOURCES_API}?limit=5`)).items[0];
    const q = (first.name || first.id).slice(0, 6);
    await page.getByPlaceholder("Search name or ID").fill(q);
    await expect(page).toHaveURL(new RegExp(`[?&]q=`));
    await settle(page);
    await expect(page.locator(`[data-resource="${first.arn}"]`)).toBeVisible();
    record("search", { q, rows: await rows(page).count() });
  });
}

test("old tag= link is rewritten (desktop dark)", async ({ browser }) => {
  const page = await openResources(browser, DESKTOP, "dark");
  const keys = (await api<ListView>(page, `${RESOURCES_API}?limit=1`)).facets.tag_keys;
  test.skip(keys.length === 0, "no tag keys");
  const key = keys[0].key;
  await page.goto(`/aws/resources?tag=${encodeURIComponent(key)}`);
  await expect(page).toHaveURL(new RegExp(`[?&]tag_key=${encodeURIComponent(key)}`));
  await expect(page).not.toHaveURL(/[?&]tag=/);
  await settle(page);
  await expect(page.locator("[data-filter-chip]").first()).toHaveText(key);
  // key=value form: rewritten to tag_value (key TAB value).
  await page.goto(`/aws/resources?tag=${encodeURIComponent(`${key}=x`)}`);
  await expect(page).toHaveURL(/[?&]tag_value=/);
  await expect(page).not.toHaveURL(/[?&]tag=/);
  await settle(page);
  record("old tag link", { url: page.url().replace(/^https?:\/\/[^/]+/, "") });
  await shot(page, DESKTOP, "dark", "aws-resources", "live-old-tag-link", false);
});

// ---------------------------------------------------------------- issue chip

async function chipRows(page: Page) {
  return page.locator("[data-resource-table] tbody tr").filter({ has: page.locator("[data-issues-chip]") });
}

for (const [vp, theme] of [[DESKTOP, "dark"], [DESKTOP, "light"]] as const) {
  test(`issue chip breakdown by mouse and keyboard ${vp.name} ${theme}`, async ({ browser }) => {
    const page = await openResources(browser, vp, theme);
    const withChip = await chipRows(page);
    const n = await withChip.count();
    test.skip(n === 0, "no resource with issues on page 1");
    const chip = withChip.first().locator("[data-issues-chip]");
    await expect(chip).toHaveText(/^\d[\d,]*\+? (Critical|High|Medium|Low)$/);
    await expect(chip).toHaveAttribute("aria-expanded", "false");

    // Hover opens, leaving closes.
    await chip.hover();
    await expect(page.locator("[data-issues-popover]")).toHaveCount(1);
    await expect(chip).toHaveAttribute("aria-expanded", "true");
    await page.mouse.move(5, 5);
    await expect(page.locator("[data-issues-popover]")).toHaveCount(0);

    // Click opens; the panel's numbers add up to its title.
    await chip.click();
    const pop = page.locator("[data-issues-popover]");
    await expect(pop).toHaveCount(1);
    const title = await pop.locator("p").first().innerText();
    const sum = (await pop.locator("[data-severity-count] span.font-mono").allInnerTexts()).reduce((a, b) => a + Number(b.replace(/,/g, "")), 0);
    expect(title).toMatch(/^\d[\d,]*\+? open issues?$/);
    expect(Number(title.replace(/[^0-9]/g, ""))).toBe(sum);
    await noDots(page, "[data-issues-popover]");
    expect(await contrastFailures(page, "[data-issues-popover]")).toEqual([]);
    await shot(page, vp, theme, "aws-resources", "live-chip-open", false);

    // Only one open at a time.
    if (n > 1) {
      await withChip.nth(1).locator("[data-issues-chip]").click();
      await expect(page.locator("[data-issues-popover]")).toHaveCount(1);
      await expect(chip).toHaveAttribute("aria-expanded", "false");
    }
    await page.keyboard.press("Escape");
    await page.mouse.click(5, 5);
    await expect(page.locator("[data-issues-popover]")).toHaveCount(0);

    // Keyboard: Enter opens, Tab into View all, Shift+Tab back, Escape closes and keeps focus.
    await chip.focus();
    const ring = await chip.evaluate((el) => {
      const s = getComputedStyle(el);
      return `${s.outlineStyle} ${s.outlineWidth} ${s.boxShadow}`;
    });
    await page.keyboard.press("Enter");
    await expect(pop).toHaveCount(1);
    await page.keyboard.press("Tab");
    const inPanel = await page.evaluate(() => (document.activeElement?.closest("[data-issues-popover]") ? document.activeElement?.textContent ?? "" : ""));
    expect(inPanel).toMatch(/^View all/);
    await shot(page, vp, theme, "aws-resources", "live-chip-keyboard-view-all", false);
    await page.keyboard.press("Shift+Tab");
    await expect(chip).toBeFocused();
    await expect(pop).toHaveCount(1);
    await page.keyboard.press("Escape");
    await expect(pop).toHaveCount(0);
    await expect(chip).toBeFocused();
    // Tab past the panel's last control lands on what follows the chip, and the panel closes.
    await page.keyboard.press("Enter");
    await page.keyboard.press("Tab");
    await page.keyboard.press("Tab");
    await expect(pop).toHaveCount(0);
    const after = await page.evaluate(() => document.activeElement?.outerHTML.slice(0, 120) ?? "");
    record(`chip keyboard ${theme}`, { ring, after });

    // The last rows: the panel opens upward and stays inside the window.
    const last = withChip.last().locator("[data-issues-chip]");
    await last.scrollIntoViewIfNeeded();
    await page.evaluate(() => {
      const m = document.querySelector("main");
      if (m) m.scrollTop = m.scrollHeight;
    });
    await last.click();
    await expect(pop).toHaveCount(1);
    const box = (await pop.boundingBox())!;
    const vh = await page.evaluate(() => window.innerHeight);
    expect(box.y, "panel top inside the window").toBeGreaterThanOrEqual(0);
    expect(box.y + box.height, "panel bottom inside the window").toBeLessThanOrEqual(vh + 1);
    await shot(page, vp, theme, "aws-resources", "live-chip-bottom-row", false);

    // View all: the Issues list for exactly this resource, with the owner chip.
    const arn = (await withChip.last().getAttribute("data-resource"))!;
    await pop.getByRole("link", { name: /^View all/ }).click();
    await expect(page).toHaveURL(/\/aws\/issues\?/);
    const u = new URL(page.url());
    expect(u.searchParams.get("owner")).toBe(arn);
    record(`view all ${theme}`, { url: u.pathname + u.search });
    await expect(page.locator("[data-owner-filter]")).toBeVisible({ timeout: 30_000 });
    await settle(page);
    await shot(page, vp, theme, "aws-issues-owner", "live-from-resources", false);
  });
}

test("issue chip by touch (mobile dark)", async ({ browser }) => {
  test.skip(!wanted(MOBILE), "AWS_RESOURCES_VIEWPORTS leaves out mobile");
  const page = await openResources(browser, MOBILE, "dark", "/aws/resources", { touch: true });
  const withChip = await chipRows(page);
  test.skip((await withChip.count()) === 0, "no resource with issues on page 1");
  const chip = withChip.first().locator("[data-issues-chip]");
  await chip.scrollIntoViewIfNeeded();
  await chip.tap();
  const pop = page.locator("[data-issues-popover]");
  await expect(pop).toHaveCount(1);
  const box = (await pop.boundingBox())!;
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(MOBILE.width + 1);
  await shot(page, MOBILE, "dark", "aws-resources", "live-chip-tap", false);
  // A tap elsewhere closes it.
  await page.locator("[data-count]").tap();
  await expect(pop).toHaveCount(0);
});

// ---------------------------------------------------------------- sort and pages

test("sort, three pages, back, forward and reload (desktop dark)", async ({ browser }) => {
  const page = await openResources(browser, DESKTOP, "dark");
  const view = await api<ListView>(page, `${RESOURCES_API}?limit=1`);
  const pages = Math.ceil(view.total / 50);
  record("paging", { total: view.total, pages });
  // Sort by name: aria-sort follows, the first rows come from A.
  const nameHead = page.locator("[data-resource-table] thead th").first();
  await nameHead.getByRole("button").click();
  await settle(page);
  await expect(nameHead).toHaveAttribute("aria-sort", "ascending");
  await expect(page).toHaveURL(/sort=name&dir=asc/);
  await nameHead.getByRole("button").click();
  await settle(page);
  await expect(nameHead).toHaveAttribute("aria-sort", "descending");
  // Region sort by keyboard.
  await page.locator("[data-resource-table] thead th").nth(4).getByRole("button").focus();
  await page.keyboard.press("Enter");
  await settle(page);
  await expect(page.locator("[data-resource-table] thead th").nth(4)).toHaveAttribute("aria-sort", "ascending");
  const regions = (await page.locator("[data-resource-table] tbody tr td:nth-child(5)").allInnerTexts()).map((s) => s.trim());
  expect(regions).toEqual([...regions].sort());
  await page.goto("/aws/resources");
  await settle(page);

  test.skip(pages < 3, `only ${view.total} resources: fewer than three pages`);
  const firstOf = async () => (await rows(page).first().getAttribute("data-resource")) ?? "";
  const p1 = await firstOf();
  await page.locator("[data-next]").click();
  await settle(page);
  await expect(page.locator("[data-range]")).toHaveText(`51–100 of ${view.total.toLocaleString("en-US")}`);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 2 of ${pages}`);
  const p2 = await firstOf();
  await page.locator("[data-next]").click();
  await settle(page);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 3 of ${pages}`);
  const p3 = await firstOf();
  expect(new Set([p1, p2, p3]).size).toBe(3);
  await shot(page, DESKTOP, "dark", "aws-resources", "live-page-3", false);
  // Reload keeps page 3.
  const rows3 = await rows(page).evaluateAll((els) => els.map((e) => e.getAttribute("data-resource")));
  await page.reload();
  await settle(page);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 3 of ${pages}`);
  expect(await rows(page).evaluateAll((els) => els.map((e) => e.getAttribute("data-resource")))).toEqual(rows3);
  // Previous goes to page 2 (history kept across the reload).
  await page.locator("[data-prev]").click();
  await settle(page);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 2 of ${pages}`);
  expect(await firstOf()).toBe(p2);
  // Back returns to page 3, Forward to page 2 again.
  await page.goBack();
  await settle(page);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 3 of ${pages}`);
  await page.goForward();
  await settle(page);
  await expect(page.locator("[data-pages]")).toHaveText(`Page 2 of ${pages}`);
  await page.locator("[data-prev]").click();
  await settle(page);
  await expect(page.locator("[data-range]")).toHaveText(`1–50 of ${view.total.toLocaleString("en-US")}`);
  await expect(page.locator("[data-prev]")).toBeDisabled();
  expect(await firstOf()).toBe(p1);
  // A sort change starts again from page 1.
  await page.locator("[data-next]").click();
  await settle(page);
  await page.locator("[data-resource-table] thead th").nth(2).getByRole("button").click();
  await settle(page);
  await expect(page.locator("[data-range]")).toHaveText(`1–50 of ${view.total.toLocaleString("en-US")}`);
});

// ---------------------------------------------------------------- CSV

function parseCsv(text: string): string[][] {
  const out: string[][] = [];
  let row: string[] = [], cell = "", q = false;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (q) {
      if (c === '"' && text[i + 1] === '"') { cell += '"'; i++; } else if (c === '"') q = false; else cell += c;
    } else if (c === '"') q = true;
    else if (c === ",") { row.push(cell); cell = ""; } else if (c === "\n") { row.push(cell.replace(/\r$/, "")); out.push(row); row = []; cell = ""; } else cell += c;
  }
  if (cell !== "" || row.length) { row.push(cell); out.push(row); }
  return out;
}

test("CSV download matches the filters (desktop dark)", async ({ browser }) => {
  const page = await openResources(browser, DESKTOP, "dark", "/aws/resources", { downloads: true });
  const all = await api<ListView>(page, `${RESOURCES_API}?limit=1`);
  const results: Record<string, unknown> = {};
  const download = async (label: string) => {
    const [d] = await Promise.all([page.waitForEvent("download"), page.locator("[data-export-csv]").click()]);
    const file = path.join(harnessResultsDir(), `resources-${label}.csv`);
    await d.saveAs(file);
    return { file, rows: parseCsv(fs.readFileSync(file, "utf8")).filter((r) => r.some((c) => c !== "")) };
  };
  const everything = await download("all");
  const header = everything.rows[0];
  results.header = header;
  expect(everything.rows.length - 1, "unfiltered CSV rows = total").toBe(all.total);
  // One type: every row is that type, the count matches.
  const t = all.facets.type[0];
  await tick(page.locator(`[data-facet="type"] [data-facet-value="${t.value}"] input`));
  await settle(page);
  const one = await download("type");
  const typeCol = header.findIndex((h) => /^type$/i.test(h));
  results.typeRows = one.rows.length - 1;
  expect(one.rows.length - 1).toBe(t.count);
  if (typeCol >= 0) expect(new Set(one.rows.slice(1).map((r) => r[typeCol]))).toEqual(new Set([one.rows[1][typeCol]]));
  const href = await page.locator("[data-export-csv]").getAttribute("href");
  expect(href).toContain(`type=${encodeURIComponent(t.value)}`);
  expect(href).toContain("format=csv");
  results.href = href;
  record("csv", results);
});

// ---------------------------------------------------------------- fixture states

/** Answer the list read with `patch(live)`, or a status. */
async function answerList(page: Page, patch: (v: ListView, url: URL) => ListView | number) {
  await page.route((u) => u.pathname === RESOURCES_API && !u.searchParams.has("format"), async (route: Route) => {
    const res = await route.fetch();
    const live = (await res.json()) as ListView;
    const out = patch(live, new URL(route.request().url()));
    if (typeof out === "number") await route.fulfill({ status: out, contentType: "application/json", body: JSON.stringify({ error: "bad query" }) });
    else await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(out) });
  });
}

function worstRows(v: ListView): ListView {
  const base = v.items[0];
  const mk = (i: number, over: Partial<Item>): Item => ({ ...base, arn: `${base.arn}-fixture-${i}`, ...over });
  const items: Item[] = [
    mk(1, { name: "", id: "i-0f3c9a1b7e2d45c68", type_label: "EC2 instance", region: "ap-southeast-5", issues: { top: "critical", count: 13, by_severity: { critical: 4, high: 3, medium: 5, low: 1 }, capped: false } }),
    mk(2, { name: "orders-export-nightly-backfill-with-a-very-long-name", id: "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill", type_label: "Lambda function", region: "ap-northeast-3", issues: { top: "high", count: 3, by_severity: { high: 3 }, capped: true } }),
    mk(3, { name: "", id: "eni-0b7d2e4a91c3f5806", type_label: "Network interface", region: "us-gov-west-1", issues: { count: 0, by_severity: null, capped: true } }),
    mk(4, { name: "ledger-db", id: "db-7QX2EXAMPLEPAYPROD", type_label: "RDS instance", region: "eu-central-2", issues: null }),
    mk(5, { name: "payments-api", id: "service/prod/payments-api", type_label: "ECS service", issues: { count: 0, by_severity: {}, capped: false } }),
    mk(6, { name: "", id: "sg-0c4f81d2a9e37b650", type_label: "Security group", issues: { top: "low", count: 1, by_severity: { low: 1 }, capped: false } }),
  ];
  return { ...v, items: [...items, ...v.items.slice(0, 44)], total: 48210, total_all: 48210 };
}

for (const [vp, theme] of ([[DESKTOP, "dark"], [DESKTOP, "light"], [MOBILE, "dark"], [MOBILE, "light"]] as const).filter(([vp]) => wanted(vp))) {
  test(`worst-case rows and states (fixture answers) ${vp.name} ${theme}`, async ({ browser }) => {
    const page = await open(browser, vp, theme, "/aws/resources");
    await waitEstateRead(page);

    // Rows: no name, middle-cut ID with copy, capped and empty issue cells, large totals.
    await answerList(page, worstRows);
    await page.goto("/aws/resources");
    await expect(table(page)).toBeVisible({ timeout: 30_000 });
    await settle(page);
    await expect(page.locator("[data-no-name]").first()).toHaveText("No name");
    const longId = page.locator("[data-id]").nth(1);
    await expect(longId.locator('[aria-hidden="true"]')).toContainText("…");
    await expect(longId.locator(".sr-only")).toHaveText("arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill");
    await expect(page.locator("[data-issues-chip]").nth(0)).toHaveText("4 Critical");
    await expect(page.locator("[data-issues-chip]").nth(1)).toHaveText("3+ High");
    // Not counted, not read and no open issues each read differently; the hidden words are sr-only text.
    const unknown = page.locator("[data-issues-unknown]").first();
    await expect(unknown).toContainText("Not counted");
    await expect(unknown.locator(".sr-only")).toHaveCount(1);
    await expect(page.locator('[data-issues-none="not_read"]').first()).toHaveText("Not read");
    const none = page.locator("[data-resource-table] [data-empty-value]").first();
    await expect(none.locator("[aria-hidden]")).toHaveText("—");
    await expect(none.locator(".sr-only")).toHaveText("No open issues");
    // The partial issue counts sit behind the top-bar warnings icon, not under the count.
    await expect(page.locator("[data-count-line] [data-issues-partial]")).toHaveCount(0);
    const issuesWarnings = await openPageWarnings(page);
    expect(issuesWarnings, "the warnings icon shows for partial issue counts").not.toBeNull();
    await expect(issuesWarnings!.locator("[data-issues-partial]")).toHaveCount(1);
    await expect(issuesWarnings!.locator("[data-issues-partial]")).toContainText("Partial issue counts:");
    await page.keyboard.press("Escape");
    await expect(issuesWarnings!).toHaveCount(0);
    await expect(page.locator("[data-count]")).toContainText("48,210 resources");
    await expect(page.locator("[data-pages]")).toHaveText("Page 1 of 965");
    // Copy button reachable by keyboard on the ID.
    const copy = page.locator("[data-copy]").nth(1);
    await copy.focus();
    await expect(copy).toBeFocused();
    expect(await copy.evaluate((e) => getComputedStyle(e).opacity)).toBe("1");
    // The copy button sits beside the ID, never over it, and the cut ID is not cut again at its end.
    const fit = await page.locator("[data-id]").nth(1).evaluate((el) => {
      const button = el.parentElement!.querySelector<HTMLElement>("[data-copy]")!;
      const btn = button.getBoundingClientRect();
      const text = (el.firstElementChild as HTMLElement).getBoundingClientRect();
      const s = getComputedStyle(button);
      // The focus ring is an outline drawn outside the button: its reach is the offset plus the width
      // (the app's ring, 2 px at 2 px, when focus came without the keyboard and none is drawn).
      const ring = s.outlineStyle === "none" ? 4 : parseFloat(s.outlineOffset) + parseFloat(s.outlineWidth);
      return { textRight: text.right, btnLeft: btn.left, ringLeft: btn.left - ring, ring, scroll: el.scrollWidth, client: el.clientWidth };
    });
    record(`copy fit ${vp.name} ${theme}`, fit);
    if (vp === DESKTOP) {
      expect(fit.btnLeft, "copy button right of the ID text").toBeGreaterThanOrEqual(fit.textRight - 0.5);
      expect(fit.ringLeft, "focus ring clear of the ID text").toBeGreaterThanOrEqual(fit.textRight + 1);
      expect(fit.scroll, "cut ID shown whole").toBeLessThanOrEqual(fit.client + 1);
    }
    await noDots(page);
    await shot(page, vp, theme, "aws-resources", "fixture-worst-rows");
    await page.locator("[data-issues-chip]").nth(0).click();
    await expect(page.locator("[data-severity-count]")).toHaveCount(4);
    await expect(page.locator("[data-issues-popover]")).toContainText("View all 13");
    await shot(page, vp, theme, "aws-resources", "fixture-four-severities", false);
    await page.keyboard.press("Escape");
    await page.mouse.click(2, 2);
    await page.locator("[data-issues-chip]").nth(1).click();
    await expect(page.locator("[data-issues-popover]")).toContainText("3+ open issues");
    await expect(page.locator("[data-issues-popover]")).toContainText("View all 3+");
    await page.mouse.click(2, 2);
    await page.unrouteAll({ behavior: "ignoreErrors" });

    // Partial: an account and a Region not read; facet values say "not read yet", never 0.
    await answerList(page, (v) => ({
      ...v,
      total_capped: true,
      facets: { ...v.facets, account: v.facets.account.map((a, i) => (i === v.facets.account.length - 1 ? { ...a, count: null } : a)) },
      coverage: { accounts: [{ account: v.facets.account.at(-1)!.value, name: v.facets.account.at(-1)!.label, read: "not_read", reason: "not_read_yet" } as never], regions: [{ region: "eu-south-2", read: "partial", reason: "first_read_in_progress" } as never] },
    }));
    await page.goto("/aws/resources");
    await settle(page);
    await expect(page.locator("[data-count]")).toContainText("+");
    // No partial line under the count: one warnings icon beside the title instead.
    await expect(page.locator("[data-count-line] [data-partial]")).toHaveCount(0);
    await expect(pageWarningsButton(page)).toHaveAttribute("aria-label", /^\d+ warnings?$/);
    await expect(page.locator('[data-facet="account"] [data-not-read]').first()).toHaveText("not read yet");
    const accountText = await page.locator('[data-facet="account"]').innerText();
    expect(accountText).not.toMatch(/\n0\n/);
    await noDots(page);
    await shot(page, vp, theme, "aws-resources", "fixture-partial");
    // Hovering the icon lists the warning with its Details link to Coverage.
    const partialWarnings = await openPageWarnings(page);
    expect(partialWarnings, "the warnings icon shows for a partial list").not.toBeNull();
    await expect(partialWarnings!.locator("[data-partial]")).toContainText("not read in full");
    await expect(partialWarnings!.locator("[data-partial] [data-details]")).toHaveAttribute("href", "/aws/coverage");
    await noDots(page);
    await shot(page, vp, theme, "aws-resources", "fixture-partial-warnings-open");
    await page.keyboard.press("Escape");
    await page.unrouteAll({ behavior: "ignoreErrors" });

    // Filters match nothing.
    await answerList(page, (v) => ({ ...v, items: [], total: 0, next_cursor: null }));
    await page.goto("/aws/resources?type=role&tag_key=team");
    await settle(page);
    await expect(page.locator("[data-empty-list]")).toContainText("No resources match these filters");
    // A ticked type keeps its label even when no resource matches.
    await expect(page.locator('[data-facet="type"] [data-facet-value="role"]')).toContainText("IAM role");
    await expect(page.locator("[data-filter-chip]").first()).toHaveText("IAM role");
    await expect(page.locator("[data-empty-list]").getByRole("button", { name: "Clear filters" })).toBeVisible();
    await expect(page.locator("[data-count]")).toContainText("0 of");
    await shot(page, vp, theme, "aws-resources", "fixture-empty-filtered");
    // No resources at all.
    await page.goto("/aws/resources");
    await settle(page);
    await expect(page.locator("[data-empty-list]")).toHaveText(/No resources/);
    await expect(page.locator("[data-empty-list]").getByRole("button")).toHaveCount(0);
    await shot(page, vp, theme, "aws-resources", "fixture-empty");
    await page.unrouteAll({ behavior: "ignoreErrors" });

    // A refused query (400).
    await answerList(page, () => 400);
    await page.goto("/aws/resources?tag_value=secret%09x");
    await expect(page.locator("[data-bad-query]")).toBeVisible({ timeout: 30_000 });
    await expect(page.locator("[data-bad-query]")).toContainText("These filters don't work together.");
    await shot(page, vp, theme, "aws-resources", "fixture-400");
    await page.unrouteAll({ behavior: "ignoreErrors" });

    // Connector off and no accounts (the coverage read answers).
    for (const [state, patch] of [
      ["off", (c: Record<string, unknown>) => ({ ...c, enabled: false })],
      ["no-accounts", (c: Record<string, unknown>) => ({ ...c, summary: { ...(c.summary as object), accounts_total: 0 } })],
    ] as const) {
      await page.route((u) => u.pathname === "/api/admin/aws/coverage", async (route) => {
        const res = await route.fetch();
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(patch(await res.json())) });
      });
      await page.goto("/aws/resources");
      await settle(page);
      await expect(page.locator(state === "off" ? "[data-aws-off]" : "main")).toBeVisible();
      await expect(table(page)).toHaveCount(0);
      const body = await page.locator("main").innerText();
      record(`state ${state} ${vp.name} ${theme}`, { text: body.split("\n").slice(0, 12).join(" | ") });
      await noDots(page);
      await shot(page, vp, theme, "aws-resources", `fixture-${state}`);
      await page.unrouteAll({ behavior: "ignoreErrors" });
    }
  });
}

// ---------------------------------------------------------------- overview

interface Overview { summary: { resources: number | null; resources_capped: boolean }; resource_types: { type: string; label: string; count: number }[] | null }

for (const vp of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`overview rows and resources card ${vp.name} ${theme}`, async ({ browser }) => {
      const page = await open(browser, vp, theme, "/aws/overview");
      await waitEstateRead(page);
      await page.goto("/aws/overview");
      await expect(page.locator('[data-section="resources"]')).toBeVisible({ timeout: 30_000 });
      await settle(page);
      const ov = await api<Overview>(page, "/api/admin/aws/overview");
      const types = ov.resource_types ?? [];
      const sum = types.reduce((n, t) => n + t.count, 0);
      expect(sum, "resource_types sum = summary resources").toBe(ov.summary.resources);
      const card = page.locator('[data-section="resources"]');
      const shown = card.locator("[data-resource-type]");
      await expect(shown).toHaveCount(Math.min(6, types.length));
      const shownText = await shown.allInnerTexts();
      types.slice(0, 6).forEach((t, i) => expect(shownText[i].replace(/\s+/g, " ").trim()).toBe(`${t.label} ${t.count.toLocaleString("en-US")}`));
      if (types.length > 6) await expect(card.locator("[data-more-types]")).toContainText(`+ ${types.length - 6} more types`);
      const link = card.getByRole("link", { name: /All resources/ });
      await expect(link).toHaveAttribute("href", "/aws/resources");
      // Row 2: Needs attention | Resources; row 3: Accounts | Changes by people.
      const r2 = page.locator('[data-overview-row="attention"]');
      const r3 = page.locator('[data-overview-row="accounts"]');
      await expect(r2.locator(":scope > section")).toHaveCount(2);
      await expect(r2.locator(":scope > section").nth(0)).toHaveAttribute("data-section", "needs-attention");
      await expect(r2.locator(":scope > section").nth(1)).toHaveAttribute("data-section", "resources");
      await expect(r3.locator(":scope > section").nth(0)).toHaveAttribute("data-section", "accounts");
      await expect(r3.locator(":scope > section").nth(1)).toHaveAttribute("data-section", "people-changes");
      const boxes = async (row: typeof r2) => Promise.all([0, 1].map(async (i) => (await row.locator(":scope > section").nth(i).boundingBox())!));
      const [a2, b2] = await boxes(r2);
      const [a3, b3] = await boxes(r3);
      record(`overview ${vp.name} ${theme}`, { r2: [a2, b2], r3: [a3, b3], types: types.length, sum });
      if (vp === DESKTOP) {
        expect(Math.abs(a2.y - b2.y)).toBeLessThan(1);
        expect(Math.abs(a2.height - b2.height), "row 2 equal heights").toBeLessThan(1);
        expect(Math.abs(a3.height - b3.height), "row 3 equal heights").toBeLessThan(1);
        expect(b2.x).toBeGreaterThan(a2.x + a2.width - 1);
      } else {
        expect(b2.y, "phone: cards stack").toBeGreaterThan(a2.y + a2.height - 1);
      }
      await noDots(page);
      const findings = (await contrastFailures(page)).map((c) => `contrast ${c}`);
      if (vp === DESKTOP && theme === "dark" && axeScript()) {
        findings.push(...(await seriousAxeFindings(page, '[data-section="resources"]')).map((a) => `axe ${a.id}: ${a.help}`));
      }
      record(`overview findings ${vp.name} ${theme}`, { findings });
      await shot(page, vp, theme, "aws-overview", "live");
      expect.soft(findings).toEqual([]);

      if (vp === DESKTOP && theme === "dark") {
        // With one account picked, the link carries the scope and the card the account's types.
        const acct = (await api<ListView>(page, `${RESOURCES_API}?limit=1`)).facets.account[0];
        await page.goto(`/aws/overview?account=${acct.value}`);
        await settle(page);
        await expect(link).toHaveAttribute("href", `/aws/resources?account=${acct.value}`);
        await link.click();
        await expect(page).toHaveURL(new RegExp(`/aws/resources\\?account=${acct.value}`));
        await settle(page);
        await expect(page.locator("[data-filter-chip]")).toHaveText([acct.label]);
        await expect(page.locator("[data-count]")).toContainText(`${(acct.count ?? 0).toLocaleString("en-US")} resources`);
      }
    });
  }
}

for (const [vp, theme] of ([[DESKTOP, "dark"], [MOBILE, "light"]] as const).filter(([vp]) => wanted(vp))) {
  test(`overview resources card null and partial (fixture answers) ${vp.name} ${theme}`, async ({ browser }) => {
    const page = await open(browser, vp, theme, "/aws/overview");
    await waitEstateRead(page);
    for (const [state, patch] of [
      ["null-types", (o: Overview) => ({ ...o, resource_types: null, summary: { ...o.summary, resources: null } })],
      ["partial-types", (o: Overview) => ({ ...o, summary: { ...o.summary, resources_capped: true } })],
      ["many-types", (o: Overview) => ({ ...o, resource_types: [...(o.resource_types ?? [])].map((t) => ({ ...t, count: t.count * 137 })), summary: { ...o.summary, resources: (o.resource_types ?? []).reduce((n, t) => n + t.count * 137, 0) } })],
    ] as const) {
      await page.route((u) => u.pathname === "/api/admin/aws/overview", async (route) => {
        const res = await route.fetch();
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(patch(await res.json())) });
      });
      await page.goto("/aws/overview");
      await expect(page.locator('[data-section="resources"]')).toBeVisible({ timeout: 30_000 });
      await settle(page);
      const card = page.locator('[data-section="resources"]');
      const text = await card.innerText();
      record(`overview ${state} ${vp.name} ${theme}`, { text: text.replace(/\n+/g, " | ") });
      if (state === "null-types") {
        await expect(card.locator("[data-resource-type]")).toHaveCount(0);
        expect(text).not.toMatch(/(^|\n)0(\n|$)/);
      }
      if (state === "partial-types") {
        await expect(card.locator("[data-partial]")).toHaveCount(0);
        const warnings = await openPageWarnings(page);
        expect(warnings, "the warnings icon shows for partial resource types").not.toBeNull();
        await expect(warnings!.locator("[data-partial]")).toBeVisible();
        await page.keyboard.press("Escape");
      }
      await noDots(page);
      await card.scrollIntoViewIfNeeded();
      await shot(page, vp, theme, "aws-overview", `fixture-${state}`);
      await page.unrouteAll({ behavior: "ignoreErrors" });
    }
  });
}


test("top bar on the AWS pages has no dot separator (desktop dark)", async ({ browser }) => {
  const page = await openResources(browser, DESKTOP, "dark");
  const text = await page.locator("main header").first().innerText();
  record("top bar", { text: text.replace(/\n+/g, " | ") });
  expect(text.split("\n").find((l) => DOTS.test(l)) ?? null, "dot separator in the top bar").toBeNull();
});

for (const theme of THEMES) {
  test(`breakdown on the last row stays in the window (fixture answer) desktop ${theme}`, async ({ browser }) => {
    const page = await open(browser, DESKTOP, theme, "/aws/resources");
    await waitEstateRead(page);
    // Every row of the page carries a four-severity chip, so the last one sits at the window's bottom edge.
    await answerList(page, (v) => ({
      ...v,
      items: v.items.map((i) => ({ ...i, issues: { top: "critical", count: 13, by_severity: { critical: 4, high: 3, medium: 5, low: 1 }, capped: false } })),
    }));
    await page.goto("/aws/resources");
    await settle(page);
    const chips = page.locator("[data-issues-chip]");
    const last = chips.last();
    await last.scrollIntoViewIfNeeded();
    // Put the last chip as low as the list scrolls: at the bottom of the table's own scroll box.
    await page.evaluate(() => {
      const box = document.querySelector<HTMLElement>("[data-resource-table] [data-list-scroll]")!;
      box.scrollTop = box.scrollHeight;
    });
    const chipBox = (await last.boundingBox())!;
    await last.click();
    const pop = page.locator("[data-issues-popover]");
    await expect(pop).toHaveCount(1);
    const box = (await pop.boundingBox())!;
    record(`bottom row ${theme}`, { chip: chipBox, panel: box });
    expect(box.y).toBeGreaterThanOrEqual(0);
    expect(box.y + box.height).toBeLessThanOrEqual(DESKTOP.height + 1);
    expect(box.y + box.height, "panel opens above the chip").toBeLessThanOrEqual(chipBox.y + 1);
    await expect(pop.getByRole("link", { name: /^View all 13/ })).toBeVisible();
    await shot(page, DESKTOP, theme, "aws-resources", "fixture-chip-last-row", false);
  });

  test(`a full page of rows fits the window (fixture answer) desktop ${theme}`, async ({ browser }) => {
    const page = await open(browser, DESKTOP, theme, "/aws/resources");
    await waitEstateRead(page);
    // 50 rows and a partial line: the tallest list page the server sends.
    await answerList(page, (v) => ({ ...worstRows(v), total_capped: true, coverage: { accounts: [], regions: [{ region: "eu-south-2", read: "partial", reason: "first_read_in_progress" } as never] } }));
    await page.goto("/aws/resources");
    await expect(table(page)).toBeVisible({ timeout: 30_000 });
    await settle(page);
    await expect(rows(page)).toHaveCount(50);
    await expect(pageWarningsButton(page)).toBeVisible();
    await expect(page.locator("[data-count-line] [data-partial]")).toHaveCount(0);
    for (const size of [{ width: 1440, height: 900 }, { width: 1280, height: 720 }]) {
      await page.setViewportSize(size);
      await page.waitForTimeout(250); // testlint:allow layout settle after the resize
      const fit = await page.evaluate(() => {
        const main = document.querySelector("main")!;
        const doc = document.scrollingElement!;
        const box = (sel: string) => {
          const r = document.querySelector(sel)?.getBoundingClientRect();
          return r ? { top: Math.round(r.top), bottom: Math.round(r.bottom) } : null;
        };
        const scroller = document.querySelector<HTMLElement>("[data-resource-table] [data-list-scroll]");
        const filters = document.querySelector<HTMLElement>("[data-filter-scroll]");
        const lastHead = document.querySelector("[data-resource-table] thead th:last-child")?.getBoundingClientRect();
        const boxRight = scroller?.getBoundingClientRect().right ?? 0;
        return {
          innerHeight: window.innerHeight,
          docScroll: doc.scrollHeight,
          mainScroll: main.scrollHeight,
          mainClient: main.clientHeight,
          pager: box("[data-pager]"),
          filterCard: box("[data-filter-card]"),
          table: box("[data-resource-table]"),
          scroller: scroller ? { scroll: scroller.scrollHeight, client: scroller.clientHeight, scrollWide: scroller.scrollWidth, clientWide: scroller.clientWidth, overflowY: getComputedStyle(scroller).overflowY } : null,
          lastHead: lastHead ? { right: Math.round(lastHead.right), boxRight: Math.round(boxRight) } : null,
          filters: filters ? { overflowY: getComputedStyle(filters).overflowY } : null,
          // Region cells whose code does not fit: a cut code hides the digit that tells ap-southeast-1 from -5.
          regionCut: Array.from(document.querySelectorAll<HTMLElement>("[data-resource-table] tbody tr td:nth-child(5)"))
            .filter((td) => td.scrollWidth > td.clientWidth)
            .map((td) => `${td.textContent} ${td.scrollWidth} > ${td.clientWidth}`),
        };
      });
      record(`fit ${size.width}x${size.height} ${theme}`, fit);
      const at = `${size.width}x${size.height}`;
      expect(fit.docScroll, `document scrolls at ${at}`).toBeLessThanOrEqual(fit.innerHeight);
      expect(fit.mainScroll, `page scrolls at ${at}`).toBeLessThanOrEqual(fit.mainClient + 1);
      expect(fit.pager, "pager").not.toBeNull();
      expect(fit.pager!.top, `pager top at ${at}`).toBeGreaterThanOrEqual(0);
      expect(fit.pager!.bottom, `pager inside the window at ${at}`).toBeLessThanOrEqual(fit.innerHeight);
      expect(fit.filterCard!.bottom, `filter card inside the window at ${at}`).toBeLessThanOrEqual(fit.innerHeight);
      expect(fit.scroller, "table scroll box").not.toBeNull();
      expect(fit.scroller!.scroll, `rows scroll inside the card at ${at}`).toBeGreaterThan(fit.scroller!.client);
      expect(fit.filters?.overflowY, "filter groups scroll on their own").toBe("auto");
      // Every column, Issues last, fits the card: no sideways scroll.
      expect(fit.lastHead, "Issues header").not.toBeNull();
      expect(fit.lastHead!.right, `Issues column inside the card at ${at}`).toBeLessThanOrEqual(fit.lastHead!.boxRight);
      expect(fit.scroller!.scrollWide, `no sideways scroll at ${at}`).toBeLessThanOrEqual(fit.scroller!.clientWide + 1);
      expect(fit.regionCut, `Region codes shown whole at ${at}`).toEqual([]);
      await page.screenshot({ path: capturePath("aws-resources", size.width, theme, `fixture-fit-${at}`), animations: "disabled" });
      // The header stays at the top of the card while the rows scroll.
      const head = page.locator("[data-resource-table] thead th").first();
      const before = (await head.boundingBox())!.y;
      await page.locator("[data-resource-table] [data-list-scroll]").evaluate((el) => (el.scrollTop = el.scrollHeight));
      await page.waitForTimeout(100); // testlint:allow paint settle after the scroll
      expect(Math.abs((await head.boundingBox())!.y - before), `sticky header at ${at}`).toBeLessThanOrEqual(1);
      await expect(rows(page).last()).toBeInViewport();
      await page.screenshot({ path: capturePath("aws-resources", size.width, theme, `fixture-fit-${at}-scrolled`), animations: "disabled" });
      await page.locator("[data-resource-table] [data-list-scroll]").evaluate((el) => (el.scrollTop = 0));
    }
    if (!wanted(MOBILE)) return;
    const cutOff = () =>
      page.evaluate(() =>
        ["[data-resource-table] [data-list-scroll]", "[data-filter-scroll]", "[data-resource-table]", "[data-filter-card]"].flatMap((sel) => {
          const el = document.querySelector<HTMLElement>(sel);
          return el && el.scrollHeight > el.clientHeight + 1 ? [`${sel} ${el.scrollHeight} > ${el.clientHeight}`] : [];
        }),
      );
    // Between the phone and the wide layout (900x800) the page scrolls as a whole: no card is cut to the window
    // while the page also scrolls, and the pager is reached by scrolling the page.
    await page.setViewportSize({ width: 900, height: 800 });
    await page.waitForTimeout(250); // testlint:allow layout settle after the resize
    const mid = await page.evaluate(() => {
      const main = document.querySelector("main")!;
      return { mainScroll: main.scrollHeight, mainClient: main.clientHeight };
    });
    record(`fit 900x800 ${theme}`, { ...mid, clipped: await cutOff() });
    expect(await cutOff(), "cut off at 900x800").toEqual([]);
    expect(mid.mainScroll, "the page scrolls at 900x800").toBeGreaterThan(mid.mainClient);
    await page.screenshot({ path: capturePath("aws-resources", 900, theme, "fixture-fit-900x800"), animations: "disabled" });
    await page.locator("[data-pager]").scrollIntoViewIfNeeded();
    await expect(page.locator("[data-pager]")).toBeInViewport();
    await page.screenshot({ path: capturePath("aws-resources", 900, theme, "fixture-fit-900x800-pager"), animations: "disabled" });
    // A phone stacks the cards and the page scrolls; nothing is cut off.
    await page.setViewportSize({ width: MOBILE.width, height: MOBILE.height });
    await page.waitForTimeout(250); // testlint:allow layout settle after the resize
    expect(await cutOff(), "cut off on a phone").toEqual([]);
    await page.locator("[data-pager]").scrollIntoViewIfNeeded();
    await expect(page.locator("[data-pager]")).toBeInViewport();
    await page.screenshot({ path: capturePath("aws-resources", MOBILE.width, theme, "fixture-fit-390x844-pager"), animations: "disabled" });
  });

  test(`keyboard only: tab order and focus rings desktop ${theme}`, async ({ browser }) => {
    const page = await openResources(browser, DESKTOP, theme);
    await page.getByPlaceholder("Search name or ID").focus();
    const stops: { tag: string; name: string; ring: boolean; where: string }[] = [];
    for (let i = 0; i < 90; i++) {
      await page.keyboard.press("Tab");
      stops.push(
        await page.evaluate(() => {
          const el = document.activeElement as HTMLElement;
          const s = getComputedStyle(el);
          const ring = (s.outlineStyle !== "none" && parseFloat(s.outlineWidth) > 0) || (s.boxShadow !== "none" && s.boxShadow !== "");
          const where = el.closest("[data-filter-card]") ? "filters" : el.closest("[data-resource-table]") ? "table" : el.closest("[data-scope-bar]") ? "bar" : "other";
          return { tag: el.tagName.toLowerCase(), name: (el.getAttribute("aria-label") || el.textContent || "").trim().slice(0, 40), ring, where };
        }),
      );
      if (stops.at(-1)!.name && /Critical|High|Medium|Low/.test(stops.at(-1)!.name) && stops.at(-1)!.where === "table") break;
    }
    record(`tab order ${theme}`, { stops });
    const noRing = stops.filter((s) => !s.ring);
    expect(stops.some((s) => s.name === "Export CSV")).toBe(true);
    expect(stops.some((s) => s.where === "filters" && s.tag === "input")).toBe(true);
    expect(stops.some((s) => s.where === "table" && /^Name/i.test(s.name))).toBe(true);
    expect(stops.at(-1)!.where, "an issue chip is reached by Tab").toBe("table");
    await shot(page, DESKTOP, theme, "aws-resources", "keyboard-chip-focus", false);
    expect.soft(noRing.map((s) => `${s.where} ${s.tag} "${s.name}"`), "focus without a visible ring").toEqual([]);
  });
}

test("rendered text of the AWS pages has no dot separator (desktop dark)", async ({ browser }) => {
  const page = await openResources(browser, DESKTOP, "dark");
  const issues = await api<{ items?: { id: string }[] }>(page, "/api/admin/aws/issues?limit=5");
  const issueId = issues.items?.[0]?.id;
  // The Resources flow's pages, Topology and Coverage must be clean; the other AWS pages are recorded.
  const flow = ["/aws/resources", "/aws/overview", "/aws/issues", ...(issueId ? [`/aws/issues/${encodeURIComponent(issueId)}`] : []), "/aws/topology", "/aws/coverage"];
  const others = ["/aws/changes", "/aws/settings", "/aws/finops"];
  const hits: Record<string, string[]> = {};
  for (const url of [...flow, ...others]) {
    await page.goto(url);
    await page.waitForLoadState("networkidle").catch(() => {});
    await expect(page.locator('[aria-busy="true"], [data-loading]')).toHaveCount(0, { timeout: 30_000 });
    // Open the "Not assessed" fold on Issues, so its line is read too.
    if (url === "/aws/issues") await page.getByRole("button", { name: "Show" }).first().click().catch(() => {});
    const text = await page.locator("body").innerText();
    hits[url] = text.split("\n").filter((l) => DOTS.test(l)).map((l) => l.trim().slice(0, 100));
  }
  record("dot grep", { issueId, hits });
  for (const url of flow) expect(hits[url], `dot separators on ${url}`).toEqual([]);
});
