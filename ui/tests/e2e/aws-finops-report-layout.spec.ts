// The FinOps monthly report's "What moved the cost" layout on a real server:
// a waterfall of one line per row with small row markers, then "Why each
// increase", one entry per marked row, on screen and in print (print media
// emulation and a PDF from the same page).
//
// The stack is the harness's aws-changes.sh browser-up on fakeaws with Cost
// Explorer on (cost-credits with the NAT step and three more increases), the
// FinOps docs stack of aws-docs-capture.sh. Nothing reaches AWS. The live
// report has four increases; 12 increases (the bridge maximum) and none
// answer the report read in the browser from a copy of the live answer, and
// their captures say "fixture".
//
// Env: E2E_AWS_FINOPS_REPORT=1 (required), AWS_FINOPS_REPORT_SCALE (default 1),
// AWS_FINOPS_REPORT_VIEWPORTS=desktop,mobile (screen widths 1440 and 390;
// default both).
import { expect, test, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";
import type { FinOpsBridgeRow, FinOpsReportView } from "../../src/lib/api";

const LIVE = process.env.E2E_AWS_FINOPS_REPORT === "1";
test.skip(!LIVE, "needs the FinOps fakeaws browser stack");

const SCALE = Number(process.env.AWS_FINOPS_REPORT_SCALE || "1");
const WANT = (process.env.AWS_FINOPS_REPORT_VIEWPORTS ?? "").split(",").map((v) => v.trim()).filter(Boolean);
const SCREEN_WIDTHS = [
  { name: "desktop", width: 1440 },
  { name: "mobile", width: 390 },
]
  .filter((v) => WANT.length === 0 || WANT.includes(v.name))
  .map((v) => v.width);
const REPORT_API = "/api/admin/aws/finops/report";
const DOTS = /[·•∙]| \. /;
// The printed content box: A4 less the 10mm page margins (finops-print.css).
const PRINT_W = Math.round((190 * 96) / 25.4);
const PRINT_H = Math.round((277 * 96) / 25.4);

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

async function open(browser: Browser, width: number, height: number): Promise<Page> {
  const context = await browser.newContext({ viewport: { width, height }, deviceScaleFactor: SCALE, colorScheme: "dark" });
  contexts.push(context);
  await context.addInitScript(() => localStorage.setItem("versus.theme", "dark"));
  const page = await context.newPage();
  await openApp(page, "/aws/finops");
  return page;
}

async function getJson<T>(page: Page, p: string): Promise<T> {
  return page.evaluate(async (u) => {
    const r = await fetch(u, { credentials: "same-origin" });
    if (!r.ok) throw new Error(`${u}: HTTP ${r.status}`);
    return r.json();
  }, p) as Promise<T>;
}

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-finops-report-layout.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(file, JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) + "\n");
}

const marked = (r: FinOpsReportView) => (r.bridge.available && !r.bridge.steady ? (r.bridge.rows ?? []).filter((x) => x.sentence || x.row_note) : []);

let ready: FinOpsReportView | null = null;
/** The live report once its four increases carry sentences and a resource-level row. */
async function liveReport(page: Page): Promise<FinOpsReportView> {
  if (ready) return ready;
  await expect
    .poll(
      async () => {
        const r = await getJson<FinOpsReportView>(page, REPORT_API).catch(() => null);
        if (!r?.enabled) return "off";
        const m = marked(r);
        return `${m.length} marked, ${m.some((x) => x.resource_id) ? "resource" : "no resource"}`;
      },
      { message: "report with four increases and a resource row", timeout: 540_000, intervals: [10_000] },
    )
    .toBe("4 marked, resource");
  ready = await getJson<FinOpsReportView>(page, REPORT_API);
  return ready;
}

/** Twelve marked rows (the bridge maximum) from the live ones, the drivers' sum kept. */
function twelve(r: FinOpsReportView): FinOpsReportView {
  const src = marked(r);
  const drivers = r.bridge.rows ?? [];
  const sum = drivers.reduce((n, x) => n + x.amount_micros, 0);
  const each = Math.round(sum / 12);
  const rows: FinOpsBridgeRow[] = Array.from({ length: 12 }, (_, i) => {
    const o = src[i % src.length];
    const suffix = i < src.length ? "" : `-${i + 1}`;
    const id = o.resource_id ? `${o.resource_id}${suffix}` : undefined;
    const label = o.resource_id && suffix ? o.label.replace(o.resource_id, id!) : i < src.length ? o.label : `${o.label} (${i + 1})`;
    return { ...o, id: `${o.id}-x${i}`, label, resource_id: id, amount_micros: i === 11 ? sum - each * 11 : each };
  });
  return { ...r, bridge: { ...r.bridge, rows } };
}

/** No increase: a steady month. */
function none(r: FinOpsReportView): FinOpsReportView {
  return { ...r, bridge: { ...r.bridge, steady: true, rows: [] } };
}

async function answer(page: Page, patch: ((r: FinOpsReportView) => FinOpsReportView) | null) {
  await page.unrouteAll({ behavior: "ignoreErrors" });
  if (!patch) return;
  await page.route((u) => u.pathname === REPORT_API, async (route) => {
    const res = await route.fetch();
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(patch(await res.json())) });
  });
}

async function layout(page: Page) {
  return page.evaluate(() => {
    const report = document.querySelector(".finops-report")!;
    const bridge = report.querySelector('section[aria-label="What moved the cost"] table');
    const pages = Array.from(report.querySelectorAll<HTMLElement>("section[data-page]"));
    const pageOf = (el: Element) => (el.closest("section[data-page]") as HTMLElement | null)?.dataset.page ?? "";
    const wfRows = bridge
      ? Array.from(bridge.querySelectorAll("tbody tr")).map((tr) => ({
          label: tr.querySelector("[data-label]")?.textContent ?? "",
          marker: tr.querySelector("[data-marker]")?.textContent ?? "",
          markerBox: (() => {
            const m = tr.querySelector("[data-marker]") as HTMLElement | null;
            if (!m) return null;
            const r = m.getBoundingClientRect();
            return { w: Math.round(r.width), h: Math.round(r.height), font: getComputedStyle(m).fontSize };
          })(),
          labelX: Math.round((tr.querySelector("[data-label]") as HTMLElement | null)?.getBoundingClientRect().left ?? 0),
          // Lines the label text takes: one rect per line box of the inline span.
          lines: (tr.querySelector("[data-label]") as HTMLElement | null)?.getClientRects().length ?? 0,
        }))
      : [];
    const entries = Array.from(report.querySelectorAll<HTMLElement>("li[data-entry]")).map((li) => {
      const r = li.getBoundingClientRect();
      const pg = li.closest("section[data-page]") as HTMLElement;
      const pr = pg.getBoundingClientRect();
      return {
        n: li.dataset.entry,
        page: pageOf(li),
        label: li.querySelector("[data-label]")?.textContent ?? "",
        marker: li.querySelector("[data-marker]")?.textContent ?? "",
        note: li.querySelector("[data-row-note]")?.textContent ?? "",
        top: Math.round(r.top - pr.top),
        bottom: Math.round(r.bottom - pr.top),
      };
    });
    const spendTop = (() => {
      const s = report.querySelector('section[aria-label="Spend by service"]');
      return s ? { page: pageOf(s), top: Math.round(s.getBoundingClientRect().top - (s.closest("section[data-page]") as HTMLElement).getBoundingClientRect().top) } : null;
    })();
    // Each marker's vertical centre against the centre of its label's first line.
    const firstLine = (el: Element) => {
      const range = document.createRange();
      range.selectNodeContents(el);
      return range.getClientRects()[0] ?? el.getBoundingClientRect();
    };
    const markerOffsets = Array.from(report.querySelectorAll<HTMLElement>("[data-marker]")).map((m) => {
      const holder = m.closest("tr, li[data-entry]")!;
      const label = holder.querySelector("[data-label]")!;
      const mr = m.getBoundingClientRect();
      const lr = firstLine(label);
      return {
        where: holder.tagName === "LI" ? "entry" : "waterfall",
        n: m.textContent ?? "",
        off: Math.round((mr.top + mr.height / 2 - (lr.top + lr.height / 2)) * 10) / 10,
      };
    });
    return {
      markerOffsets,
      colspanRows: bridge ? bridge.querySelectorAll("td[colspan]").length : 0,
      wfRows,
      entries,
      spendTop,
      pages: pages.map((p) => ({
        n: p.dataset.page,
        scroll: p.scrollHeight,
        client: p.clientHeight,
        width: Math.round(p.getBoundingClientRect().width),
        footer: (p.querySelector(".finops-page-footer")?.textContent ?? "").trim(),
        footerTop: Math.round((p.querySelector(".finops-page-footer")?.getBoundingClientRect().top ?? 0) - p.getBoundingClientRect().top),
      })),
      text: (report as HTMLElement).innerText,
    };
  });
}

type Layout = Awaited<ReturnType<typeof layout>>;

function check(l: Layout, r: FinOpsReportView, label: string, sheet = true): string[] {
  const out: string[] = [];
  const m = marked(r);
  if (l.colspanRows > 0) out.push(`${label}: ${l.colspanRows} sentence rows inside the waterfall`);
  if (l.entries.length !== m.length) out.push(`${label}: ${l.entries.length} list entries for ${m.length} marked rows`);
  l.entries.forEach((e, i) => {
    if (e.marker !== String(i + 1)) out.push(`${label}: entry ${i + 1} marker "${e.marker}"`);
    if (m[i] && e.label !== m[i].label) out.push(`${label}: entry ${i + 1} label "${e.label}" is not the full label "${m[i].label}"`);
  });
  const markers = l.wfRows.filter((w) => w.marker);
  if (markers.length !== m.length) out.push(`${label}: ${markers.length} waterfall markers for ${m.length} marked rows`);
  markers.forEach((w, i) => {
    if (w.marker !== String(i + 1)) out.push(`${label}: waterfall marker ${i + 1} reads "${w.marker}"`);
    if (w.markerBox && (w.markerBox.w > 12 || w.markerBox.font !== "8px")) out.push(`${label}: marker ${w.marker} ${JSON.stringify(w.markerBox)}`);
    if (/ through | \/ /.test(w.label) && m[i]?.resource_id && w.label.includes(m[i].resource_id!)) out.push(`${label}: waterfall row ${i + 1} keeps the resource "${w.label}"`);
  });
  // Every marker sits on its label's line: centres within 2 px.
  for (const o of l.markerOffsets) if (Math.abs(o.off) > 2) out.push(`${label}: ${o.where} marker ${o.n} is ${o.off} px off its label's centre`);
  // Unmarked driver rows keep their full label.
  for (const row of r.bridge.rows ?? []) {
    if (row.sentence || row.row_note) continue;
    if (!l.wfRows.some((w) => w.label === row.label)) out.push(`${label}: unmarked row "${row.label}" lost its full label`);
  }
  // Labels align: marked and unmarked rows start at the same x.
  // On a phone the sheet is the screen's width and long labels wrap by design; the A4 sheet keeps one line.
  const xs = new Set(l.wfRows.map((w) => w.labelX));
  if (sheet && xs.size > 1) out.push(`${label}: waterfall labels start at ${[...xs].join(",")}`);
  if (sheet && l.wfRows.some((w) => w.lines > 1)) out.push(`${label}: a waterfall row wraps: ${l.wfRows.filter((w) => w.lines > 1).map((w) => w.label).join(" | ")}`);
  const dot = l.text.split("\n").find((x) => DOTS.test(x));
  if (dot) out.push(`${label}: dot separator "${dot.slice(0, 80)}"`);
  // Print: entries before "Spend by service" when both are on page 2; no page overflows.
  const sp = l.spendTop;
  if (sp && l.entries.some((e) => Number(e.page) > Number(sp.page) || (e.page === sp.page && e.bottom > sp.top))) out.push(`${label}: an entry sits after Spend by service`);
  return out;
}

async function shotSheet(page: Page, width: number, name: string, state: string) {
  const h = await page.evaluate(() => (document.querySelector(".finops-report") as HTMLElement).scrollHeight);
  await page.setViewportSize({ width, height: h + 40 });
  await page.waitForTimeout(300); // testlint:allow layout settle after the resize
  const out = capturePath(name, width, "light", state);
  await page.screenshot({ path: out, animations: "disabled", fullPage: true });
  return out;
}

for (const [state, patch] of [
  ["live-4-increases", null],
  ["fixture-12-increases", twelve],
  ["fixture-no-increases", none],
] as const) {
  test(`report layout ${state}`, async ({ browser }) => {
    test.setTimeout(720_000);
    const page = await open(browser, 1440, 900);
    const live = await liveReport(page);
    const report = patch ? patch(live) : live;
    await answer(page, patch);
    const findings: string[] = [];

    // Screen, 1440 and 390 (AWS_FINOPS_REPORT_VIEWPORTS).
    for (const width of SCREEN_WIDTHS) {
      await page.setViewportSize({ width, height: 900 });
      await page.goto("/aws/finops/report");
      await expect(page.locator('.finops-report section[data-page="1"]')).toBeVisible({ timeout: 30_000 });
      await page.waitForLoadState("networkidle").catch(() => {});
      const l = await layout(page);
      findings.push(...check(l, report, `screen ${width}`, width >= 840));
      record(`${state} screen ${width}`, { entries: l.entries.map((e) => ({ n: e.n, page: e.page })), wf: l.wfRows.map((w) => `${w.marker || "-"} ${w.label}`), spend: l.spendTop });
      await shotSheet(page, width, "aws-finops-report", `${state}-screen`);
    }

    // Print media, at the printed content width.
    await page.setViewportSize({ width: PRINT_W, height: PRINT_H });
    await page.emulateMedia({ media: "print" });
    await page.goto("/aws/finops/report");
    await expect(page.locator('.finops-report section[data-page="1"]')).toBeVisible({ timeout: 30_000 });
    await page.waitForLoadState("networkidle").catch(() => {});
    const l = await layout(page);
    findings.push(...check(l, report, "print"));
    for (const p of l.pages) if (p.scroll > p.client + 1) findings.push(`print: page ${p.n} overflows (${p.scroll} > ${p.client})`);
    // The PDF clips at a whole pixel inside the 190 mm printable box: every border and pill
    // stays at least 1 px inside the sheet's edges, so none loses its side on paper.
    const flush = await page.evaluate(() =>
      [...document.querySelectorAll(".finops-page")].flatMap((sheet) => {
        const edge = sheet.getBoundingClientRect();
        return [...sheet.querySelectorAll("*")].flatMap((el) => {
          const s = getComputedStyle(el);
          const r = el.getBoundingClientRect();
          const bordered = parseFloat(s.borderRightWidth) > 0 || parseFloat(s.borderLeftWidth) > 0;
          if (!bordered || r.width === 0) return [];
          return r.right > edge.right - 1 + 0.01 || r.left < edge.left + 1 - 0.01
            ? [`${el.tagName.toLowerCase()}.${(el.getAttribute("class") ?? "").split(" ").slice(0, 3).join(".")} ${r.left.toFixed(1)}..${r.right.toFixed(1)} in ${edge.left.toFixed(1)}..${edge.right.toFixed(1)}`]
            : [];
        });
      }),
    );
    for (const f of flush) findings.push(`print: border on the sheet's edge: ${f}`);
    // Every sheet says "Page N of M", in order, M the number of sheets.
    l.pages.forEach((p, i) => {
      if (p.footer !== `Page ${i + 1} of ${l.pages.length}`) findings.push(`print: sheet ${i + 1} footer reads "${p.footer}"`);
    });
    // No entry is split: each ends above its own sheet's footer.
    for (const e of l.entries) {
      const sheet = l.pages.find((p) => p.n === e.page);
      if (!sheet || e.bottom > sheet.footerTop) findings.push(`print: entry ${e.n} on sheet ${e.page} runs to ${e.bottom}, footer at ${sheet?.footerTop}`);
    }
    // Page 1 keeps the cards and the whole waterfall.
    if (l.wfRows.length === 0 && !report.bridge.steady) findings.push("print: no waterfall");
    record(`${state} print`, { pages: l.pages, entries: l.entries, spend: l.spendTop });
    await shotSheet(page, PRINT_W, "aws-finops-report", `${state}-print`);

    // PDF of the same page.
    const pdf = path.join(harnessResultsDir(), `aws-finops-report-${state}.pdf`);
    await page.pdf({ path: pdf, format: "A4", printBackground: true, preferCSSPageSize: true });
    const raw = fs.readFileSync(pdf, "latin1");
    const pdfPages = (raw.match(/\/Type\s*\/Page[^s]/g) ?? []).length;
    record(`${state} pdf`, { pdf, pages: pdfPages });
    if (pdfPages !== l.pages.length) findings.push(`pdf: ${pdfPages} pages for ${l.pages.length} sheets`);
    await page.emulateMedia({ media: "screen" });

    expect(findings).toEqual([]);
  });
}

// A user prints from an ordinary desktop window; the PDF is the browser's own print of the route.
for (const theme of ["dark", "light"] as const) {
  test(`print from a desktop window, app theme ${theme}`, async ({ browser }) => {
    test.setTimeout(600_000);
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: theme });
    contexts.push(context);
    await context.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
    const page = await context.newPage();
    await openApp(page, "/aws/finops");
    await liveReport(page);
    await page.goto("/aws/finops/report");
    await expect(page.locator('.finops-report section[data-page="2"]')).toBeVisible({ timeout: 30_000 });
    await page.waitForLoadState("networkidle").catch(() => {});
    // The report on screen from the app theme, as the user sees it before printing: a light sheet either way.
    await expect(page.locator(".finops-report")).toHaveAttribute("data-theme", "light");
    await page.screenshot({ path: capturePath("aws-finops-report", 1440, theme, "live-app-theme-screen"), animations: "disabled" });
    await page.emulateMedia({ media: "print" });
    const chain = await page.evaluate(() => {
      const out: string[] = [];
      for (let e: Element | null = document.querySelector('.finops-report section[data-page="2"]'); e; e = e.parentElement) {
        const s = getComputedStyle(e);
        out.push(`${e.tagName.toLowerCase()}.${(e.getAttribute("class") ?? "").split(" ").slice(0, 4).join(".")} h=${s.height} ovf=${s.overflow} pos=${s.position} bg=${s.backgroundColor}`);
      }
      return out;
    });
    const sheets = await page.locator(".finops-report section[data-page]").count();
    const pdf = path.join(harnessResultsDir(), `aws-finops-report-desktop-window-${theme}.pdf`);
    await page.pdf({ path: pdf, format: "A4", printBackground: true });
    const pages = (fs.readFileSync(pdf, "latin1").match(/\/Type\s*\/Page[^s]/g) ?? []).length;
    // In print, no ancestor may clip the report: a clipped box prints only its first page.
    const clipped = await page.evaluate(() => {
      const report = document.querySelector(".finops-report") as HTMLElement;
      const h = report.getBoundingClientRect().height;
      const out: string[] = [];
      for (let e = report.parentElement; e; e = e.parentElement) {
        const s = getComputedStyle(e);
        if (/hidden|clip|auto|scroll/.test(s.overflowY) && e.getBoundingClientRect().height + 1 < h) out.push(`${e.tagName.toLowerCase()}.${e.className} ${s.overflowY} ${Math.round(e.getBoundingClientRect().height)}px < ${Math.round(h)}px`);
      }
      return out;
    });
    record(`print from desktop window ${theme}`, { pdf, pages, sheets, chain, clipped });
    expect(pages).toBe(sheets);
    expect(clipped, "an ancestor clips the printed report").toEqual([]);
  });
}
