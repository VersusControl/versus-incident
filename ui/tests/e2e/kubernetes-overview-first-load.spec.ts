import { expect, test, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { spawn } from "node:child_process";
import { openApp } from "./helpers";
import { HARNESS_DIR_MISSING, capturePath, harnessDir, harnessPath, harnessResultsDir } from "./support/capture";

// Kubernetes Overview first load, sampled like a user sees it.
//
// A live stack with a multi-cluster fleet is required; nothing is intercepted.
// The page's own fetch calls are observed (not changed) so every 100 ms sample
// knows which reads are still pending. From the click on a cluster in the
// cluster list to the settled Overview, both cards (Cluster health, and the
// Timeline counts plus issue rows) are recorded, and every sample must hold:
//   - no "Unknown" while the read it depends on has not answered;
//   - every count skeleton is labelled "Loading" for screen readers;
//   - the health header and the count tiles keep their height when data lands;
//   - a capped change count reads "1,000+", the warnings chip matches
//     `current_totals.warning`, and nothing flashes empty on the way.
//
//   E2E_KUBERNETES_OVERVIEW_CLUSTER   cluster id to open from the cluster list (required)
//   E2E_KUBERNETES_OVERVIEW_OPENS     timed opens per viewport and theme (default 12)
//   E2E_KUBERNETES_OVERVIEW_RESTART=1 also restart the app through the harness and
//                                     open the Overview while it checks stored data
//   E2E_AXE_SCRIPT                    path to axe.min.js for the accessibility scan

const cluster = (process.env.E2E_KUBERNETES_OVERVIEW_CLUSTER ?? "").trim();
const opens = Math.max(1, Number(process.env.E2E_KUBERNETES_OVERVIEW_OPENS || 12));
const surface = "kubernetes-overview-first-load";

type Answer = { kind: string; status: number; sent: number; answered: number; code?: string; retryAfter?: string; body?: Record<string, unknown> };
type Sample = {
  t: number; url: string; pending: Record<string, number>; answered: Record<string, number>;
  healthPresent: boolean; brokenChip: string | null; warningsChip: string | null; healthLoading: number; unlabelledLoading: number;
  timelinePresent: boolean; brokenState: string | null; changeState: string | null; brokenText: string | null; changeText: string | null;
  rows: number; timelineLoading: boolean; checking: boolean; unavailable: boolean; overviewSkeleton: boolean; spoken: string | null;
  unknown: string[]; panel: string; caption: { text: string; overflow: boolean; inside: boolean } | null; bars: Array<{ height: string; notCounted: boolean }>; healthH: number | null; tilesH: number | null; timelineH: number | null; belowTop: number | null;
};
type Recording = { t0: number; samples: Sample[]; answers: Answer[]; firsts: Record<string, number>; done: boolean; settledAt?: number };

// Runs in the page before any app code: observes fetch and exposes the sampler.
function instrument() {
  type W = Window & { __ovl: Recording; __ovlArm: () => void };
  const w = window as unknown as W;
  const kinds: Array<[string, RegExp]> = [["issues", /\/api\/admin\/kubernetes\/issues$/], ["changes", /\/api\/admin\/kubernetes\/changes$/], ["overview", /\/api\/admin\/kubernetes\/overview$/], ["sync", /\/api\/admin\/kubernetes\/sync$/]];
  const rec: Recording = { t0: 0, samples: [], answers: [], firsts: {}, done: false };
  w.__ovl = rec;
  const pending: Record<string, number> = { issues: 0, changes: 0, overview: 0, sync: 0 };
  const answered: Record<string, number> = { issues: 0, changes: 0, overview: 0, sync: 0 };
  const original = window.fetch.bind(window);
  window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    const url = new URL(raw, location.href);
    const kind = kinds.find(([, re]) => re.test(url.pathname))?.[0];
    if (!kind || (kind === "issues" && url.searchParams.get("broken") !== "true")) return original(input, init);
    const sent = performance.now();
    pending[kind]++;
    try {
      const response = await original(input, init);
      let body: Record<string, unknown> | undefined;
      let code: string | undefined;
      try {
        const json = await response.clone().json();
        if (response.ok) {
          if (kind === "issues") body = { authority: json.authority, partial: json.partial, items: json.items?.length ?? 0, broken_total: json.broken?.total, count_capped: json.count_capped, current_totals: json.current_totals, names: (json.items ?? []).map((i: { root?: { name?: string } }) => i.root?.name) };
          else if (kind === "changes") body = { authority: json.authority, buckets: json.buckets, items: json.items?.length ?? 0, total: json.total, count_capped: json.count_capped, count_unknown: json.count_unknown, next: Boolean(json.next) };
        } else code = json?.error?.code ?? json?.code;
      } catch { /* a body that is not JSON */ }
      rec.answers.push({ kind, status: response.status, sent: sent - rec.t0, answered: performance.now() - rec.t0, code, retryAfter: response.headers.get("retry-after") ?? undefined, body });
      answered[kind]++;
      return response;
    } finally {
      pending[kind]--;
    }
  };
  const text = (el: Element | null) => el ? (el.textContent ?? "").replace(/\s+/g, " ").trim() : null;
  const visible = (el: Element) => el.getClientRects().length > 0 && getComputedStyle(el).visibility !== "hidden";
  const height = (el: Element | null | undefined) => el ? Math.round(el.getBoundingClientRect().height * 10) / 10 : null;
  function sample(): Sample {
    const health = document.querySelector('section[aria-label="Cluster health"]');
    const timeline = document.querySelector('section[aria-label="Break timeline"]');
    const broken = timeline?.querySelector("button[data-broken-count]") ?? null;
    const change = timeline?.querySelector("button[data-change-count]") ?? null;
    const shown = (button: Element | null) => button ? text(Array.from(button.querySelectorAll("strong")).find(visible) ?? null) : null;
    const loading = Array.from(document.querySelectorAll('[data-count-state="loading"]'));
    const unknown: string[] = [];
    for (const card of [health, timeline]) {
      if (!card) continue;
      const walker = document.createTreeWalker(card, NodeFilter.SHOW_TEXT);
      for (let node = walker.nextNode(); node; node = walker.nextNode()) if (/unknown/i.test(node.textContent ?? "") && node.parentElement && visible(node.parentElement)) unknown.push((node.textContent ?? "").trim());
    }
    if (broken?.getAttribute("data-broken-count") === "unknown") unknown.push("data-broken-count=unknown");
    if (change?.getAttribute("data-change-count") === "unknown") unknown.push("data-change-count=unknown");
    const below = timeline?.nextElementSibling ?? null;
    return {
      t: Math.round(performance.now() - rec.t0), url: location.search, pending: { ...pending }, answered: { ...answered },
      healthPresent: Boolean(health),
      brokenChip: health ? text(Array.from(health.querySelectorAll("button.pill")).find((b) => /broken/i.test(b.textContent ?? "")) ?? null) : null,
      warningsChip: health ? text(health.querySelector("[data-warnings-chip]")) : null,
      healthLoading: health ? health.querySelectorAll('[data-count-state="loading"]').length : 0,
      unlabelledLoading: loading.filter((el) => !/Loading/.test(text(el.querySelector(".sr-only")) ?? "")).length,
      timelinePresent: Boolean(timeline), brokenState: broken?.getAttribute("data-broken-count") ?? null, changeState: change?.getAttribute("data-change-count") ?? null,
      brokenText: shown(broken), changeText: shown(change),
      rows: timeline ? timeline.querySelectorAll("article").length : 0,
      timelineLoading: Boolean(document.querySelector('[aria-label="Loading break timeline"]')),
      checking: Boolean(document.querySelector("[data-checking-access]")),
      unavailable: /Break timeline unavailable/.test(text(timeline) ?? ""),
      overviewSkeleton: Boolean(document.querySelector('[aria-label="Loading Kubernetes overview"], [aria-label="Loading cluster sync status"]')),
      spoken: text(document.querySelector("[data-overview-counts]")),
      unknown,
      // What the view panel holds, for a sample that breaks an invariant.
      panel: (() => { const tab = document.querySelector('[role="tabpanel"]'); if (!tab) return "<no tabpanel>"; const labels = Array.from(tab.querySelectorAll("[aria-label]")).slice(0, 6).map((el) => el.getAttribute("aria-label")); return `${(tab as HTMLElement).innerText.replace(/\s+/g, " ").trim().slice(0, 160)} | labels: ${labels.join("; ")} | children ${tab.children.length}`; })(),
      caption: (() => {
        const el = change?.querySelector("[data-bucket-caption]") as HTMLElement | null | undefined;
        if (!el || !change) return null;
        const r = el.getBoundingClientRect(), t = change.getBoundingClientRect();
        return { text: (el.textContent ?? "").trim(), overflow: el.scrollWidth > el.clientWidth + 1 || el.scrollHeight > el.clientHeight + 1, inside: r.left >= t.left - 1 && r.right <= t.right + 1 && r.top >= t.top - 1 && r.bottom <= t.bottom + 1 };
      })(),
      bars: Array.from(change?.querySelectorAll('[role="img"] > span') ?? []).map((bar) => ({ height: (bar as HTMLElement).style.height, notCounted: bar.getAttribute("data-bucket") === "not-counted" })),
      healthH: height(health), tilesH: height(change?.parentElement), timelineH: height(timeline),
      belowTop: below ? Math.round(below.getBoundingClientRect().top + window.scrollY) : null,
    };
  }
  function settled(s: Sample) {
    const rowsDone = s.rows > 0 || s.brokenText === "0";
    const countDone = s.changeState === "known" || s.changeText === "Off";
    const chipsDone = s.healthPresent && s.healthLoading === 0 && s.warningsChip !== null;
    return rowsDone && countDone && chipsDone && s.pending.issues === 0 && s.pending.changes === 0;
  }
  w.__ovlArm = () => {
    rec.samples = []; rec.answers = []; rec.firsts = {}; rec.done = false; rec.settledAt = undefined;
    const start = () => {
      rec.t0 = performance.now();
      const firsts = (now: number) => {
        const timeline = document.querySelector('section[aria-label="Break timeline"]');
        const mark = (key: string, ok: boolean) => { if (ok && rec.firsts[key] === undefined) rec.firsts[key] = Math.round(now - rec.t0); };
        mark("health", Boolean(document.querySelector('section[aria-label="Cluster health"]')));
        mark("timeline", Boolean(timeline));
        mark("rows", Boolean(timeline?.querySelector("article")));
        mark("brokenCount", timeline?.querySelector("button[data-broken-count]")?.getAttribute("data-broken-count") === "known");
        mark("changeCount", timeline?.querySelector("button[data-change-count]")?.getAttribute("data-change-count") === "known");
        mark("warningsChip", Boolean(document.querySelector('section[aria-label="Cluster health"] [data-warnings-chip]')));
        mark("checking", Boolean(document.querySelector("[data-checking-access]")));
      };
      new MutationObserver(() => firsts(performance.now())).observe(document.body, { subtree: true, childList: true, attributes: true, characterData: true });
      const timer = setInterval(() => {
        const s = sample();
        rec.samples.push(s);
        if (rec.settledAt === undefined && settled(s)) rec.settledAt = s.t;
        if ((rec.settledAt !== undefined && s.t - rec.settledAt >= 1000) || s.t > 30_000) { clearInterval(timer); rec.done = true; }
      }, 100);
      rec.samples.push(sample());
    };
    document.addEventListener("click", start, { capture: true, once: true });
  };
}

function percentile(values: number[], p: number): number {
  const sorted = [...values].sort((a, b) => a - b);
  if (!sorted.length) return NaN;
  return sorted[Math.min(sorted.length - 1, Math.ceil((p / 100) * sorted.length) - 1)];
}

async function prepare(page: Page, theme: "light" | "dark") {
  await page.emulateMedia({ colorScheme: theme });
  await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  await page.addInitScript(instrument);
}

/** Opens the cluster from the cluster list and records until the Overview settles. */
async function openFromList(page: Page, reload = true): Promise<Recording> {
  if (reload) await page.goto("/agent/kubernetes");
  const card = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
  await expect(card).toBeVisible({ timeout: 30_000 });
  await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
  await card.getByRole("link").first().click();
  await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 40_000, polling: 200 });
  return page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
}

/** Every invariant of one recording; returns the failures as words. */
function violations(rec: Recording): string[] {
  const out: string[] = [];
  const firstOk = (kind: string) => rec.answers.find((a) => a.kind === kind && a.status === 200)?.answered ?? Infinity;
  const lastIssues = [...rec.answers].reverse().find((a) => a.kind === "issues" && a.status === 200)?.body;
  const lastChanges = [...rec.answers].reverse().find((a) => a.kind === "changes" && a.status === 200)?.body;
  let countShown = false, brokenShown = false, rowsShown = 0;
  for (const s of rec.samples) {
    if (s.unknown.length) {
      const issuesOpen = s.pending.issues > 0 || s.t < firstOk("issues");
      const changesOpen = s.pending.changes > 0 || s.t < firstOk("changes");
      out.push(`t=${s.t}ms "Unknown" shown (${s.unknown.join(" | ")})${issuesOpen || changesOpen ? " while a read was pending" : ""}`);
    }
    if (s.unlabelledLoading) out.push(`t=${s.t}ms ${s.unlabelledLoading} count skeleton(s) without a "Loading" label`);
    const retrying = /Trying again/.test(s.panel);
    if (s.url.includes("cluster=") && !s.healthPresent && !s.overviewSkeleton && !s.checking && !retrying) out.push(`t=${s.t}ms blank Overview: no card, skeleton or checking state (${s.panel.slice(0, 120)})`);
    if (/Narrow the namespace|Couldn't load Kubernetes overview/i.test(s.panel)) out.push(`t=${s.t}ms failure copy while retrying: ${s.panel.slice(0, 140)}`);
    if (s.healthPresent && !s.timelinePresent) out.push(`t=${s.t}ms Cluster health shown without the Timeline card`);
    if (s.unavailable) out.push(`t=${s.t}ms "Break timeline unavailable"`);
    if (countShown && s.changeState !== "known") out.push(`t=${s.t}ms change count went back to ${s.changeState}`);
    if (brokenShown && s.brokenState !== "known") out.push(`t=${s.t}ms broken count went back to ${s.brokenState}`);
    if (rowsShown && s.rows < rowsShown) out.push(`t=${s.t}ms issue rows dropped from ${rowsShown} to ${s.rows}`);
    if (s.brokenText === "0" && (lastIssues?.broken_total as number) > 0) out.push(`t=${s.t}ms broken count flashed 0 before ${lastIssues?.broken_total}`);
    countShown ||= s.changeState === "known";
    brokenShown ||= s.brokenState === "known";
    rowsShown = Math.max(rowsShown, s.rows);
  }
  const shown = rec.samples.filter((s) => s.healthPresent && s.timelinePresent);
  for (const key of ["healthH", "tilesH"] as const) {
    const values = [...new Set(shown.map((s) => s[key]).filter((v): v is number => v !== null))];
    if (values.length && Math.max(...values) - Math.min(...values) > 1) out.push(`${key} changed while loading: ${values.join(" -> ")} px`);
  }
  // The cards below the Timeline must not jump when the issue rows land.
  const below = [...new Set(shown.map((s) => s.belowTop).filter((v): v is number => v !== null))];
  if (below.length && Math.max(...below) - Math.min(...below) > 1) out.push(`content below the Timeline moved ${Math.max(...below) - Math.min(...below)} px while loading (top ${below.join(" -> ")} px; Timeline height ${[...new Set(shown.map((s) => s.timelineH))].join(" -> ")} px)`);
  const end = rec.samples.at(-1);
  if (!end || rec.settledAt === undefined) out.push("never settled within 30 s");
  else {
    if (lastChanges?.count_capped && end.changeText !== "1,000+") out.push(`capped change count shown as "${end.changeText}", not "1,000+"`);
    if (lastChanges && !lastChanges.count_capped && !lastChanges.count_unknown && typeof lastChanges.total === "number" && end.changeText !== (lastChanges.total as number).toLocaleString("en-US")) out.push(`change count "${end.changeText}" differs from total ${lastChanges.total}`);
    // The twelve bars follow the answer's buckets: a number is a bar of its
    // share of the peak (an empty interval a low stub), null is "not counted".
    const buckets = lastChanges?.buckets as Array<number | null> | undefined;
    if (Array.isArray(buckets) && buckets.some((value) => value === null)) {
      if (end.caption?.text !== "Older intervals not counted in full") out.push(`capped bars without the caption (got ${JSON.stringify(end.caption)})`);
      else if (end.caption.overflow || !end.caption.inside) out.push(`bucket caption overflows its tile (${JSON.stringify(end.caption)})`);
    }
    if (Array.isArray(buckets) && buckets.length === 12) {
      const peak = Math.max(1, ...buckets.map((value) => value ?? 0));
      buckets.forEach((value, i) => {
        const bar = end.bars[i];
        if (!bar) { out.push(`bar ${i} missing`); return; }
        if (value === null) { if (!bar.notCounted) out.push(`bar ${i}: bucket null but drawn as ${bar.height}`); return; }
        const expected = value ? Math.max(12, (value / peak) * 100) : 8;
        if (bar.notCounted || Math.abs(parseFloat(bar.height) - expected) > 0.5) out.push(`bar ${i}: bucket ${value} drawn as ${bar.notCounted ? "not counted" : bar.height}, expected ${expected.toFixed(1)}%`);
      });
    }
    const warning = (lastIssues?.current_totals as Record<string, number> | undefined)?.warning;
    if (lastIssues && warning === undefined) out.push("issue answer has no current_totals.warning");
    const expected = warning === undefined ? undefined : `${warning.toLocaleString("en-US")} ${warning === 1 ? "warning" : "warnings"}`;
    if (expected && end.warningsChip !== expected) out.push(`warnings chip "${end.warningsChip}" differs from current_totals "${expected}"`);
    if (lastIssues && typeof lastIssues.broken_total === "number" && end.brokenText !== (lastIssues.count_capped ? "1,000+" : (lastIssues.broken_total as number).toLocaleString("en-US"))) out.push(`broken count "${end.brokenText}" differs from answer ${lastIssues.broken_total}`);
  }
  return out;
}

function timing(rec: Recording) {
  const shift = (key: "timelineH" | "belowTop") => [...new Set(rec.samples.filter((s) => s.healthPresent).map((s) => s[key]).filter((v) => v !== null))];
  return {
    rows: rec.firsts.rows ?? null, count: rec.firsts.changeCount ?? null, broken: rec.firsts.brokenCount ?? null, health: rec.firsts.health ?? null,
    warnings: rec.firsts.warningsChip ?? null, settled: rec.settledAt ?? null,
    issuesSent: rec.answers.find((a) => a.kind === "issues")?.sent ?? null, changesSent: rec.answers.find((a) => a.kind === "changes")?.sent ?? null, overviewSent: rec.answers.find((a) => a.kind === "overview")?.sent ?? null,
    issuesRequests: rec.answers.filter((a) => a.kind === "issues").length, changesRequests: rec.answers.filter((a) => a.kind === "changes").length,
    capped: rec.answers.some((a) => a.kind === "changes" && a.body?.count_capped), changeText: rec.samples.at(-1)?.changeText, warningsChip: rec.samples.at(-1)?.warningsChip, brokenChip: rec.samples.at(-1)?.brokenChip,
    timelineHeights: shift("timelineH"), belowTops: shift("belowTop"),
  };
}

function writeResult(name: string, value: unknown) {
  const dir = harnessResultsDir();
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, name), JSON.stringify(value, null, 2));
}

const viewports = [{ width: 1440, height: 900 }, { width: 390, height: 844 }];
const themes = ["light", "dark"] as const;

test.describe("Kubernetes Overview first load sampler", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  for (const viewport of viewports) for (const theme of themes) {
    test.describe(`${viewport.width} ${theme}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      test(`samples both cards from the click to settle ${viewport.width} ${theme}`, async ({ page }) => {
        test.setTimeout(opens * 45_000 + 120_000);
        await prepare(page, theme);
        await openApp(page, "/agent/kubernetes");
        const runs: Array<{ open: number; timing: ReturnType<typeof timing>; violations: string[]; recording: Recording }> = [];
        for (let open = 1; open <= opens; open++) {
          const rec = await openFromList(page);
          runs.push({ open, timing: timing(rec), violations: violations(rec), recording: rec });
        }
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "settled"), fullPage: true, animations: "disabled" });
        // One more open on a slow network (1.2 s per request), so the loading
        // state is on screen long enough to see and capture.
        const cdp = await page.context().newCDPSession(page);
        await cdp.send("Network.enable");
        await page.goto("/agent/kubernetes");
        const card = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
        await expect(card).toBeVisible({ timeout: 30_000 });
        await cdp.send("Network.emulateNetworkConditions", { offline: false, latency: 1200, downloadThroughput: -1, uploadThroughput: -1 });
        await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
        await card.getByRole("link").first().click();
        // Whichever loading state the page reaches first: the Overview
        // skeleton, a count skeleton, or the Timeline's row skeleton.
        await expect(page.locator('[aria-label="Loading Kubernetes overview"], [data-count-state="loading"], [aria-label="Loading break timeline"]').first()).toBeVisible({ timeout: 20_000 });
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "loading-slow-network"), fullPage: true, animations: "disabled" });
        await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 60_000, polling: 200 });
        const slow = await page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
        await cdp.send("Network.emulateNetworkConditions", { offline: false, latency: 0, downloadThroughput: -1, uploadThroughput: -1 });
        const slowRun = { timing: timing(slow), violations: violations(slow), recording: slow };
        const rows = runs.map((r) => r.timing.rows).filter((v): v is number => v !== null);
        const counts = runs.map((r) => r.timing.count).filter((v): v is number => v !== null);
        const gaps = runs.map((r) => r.timing.rows !== null && r.timing.count !== null ? Math.abs(r.timing.rows - r.timing.count) : NaN).filter(Number.isFinite);
        const summary = {
          viewport: viewport.width, theme, opens, cluster,
          rows: { p50: percentile(rows, 50), p95: percentile(rows, 95), max: Math.max(...rows), n: rows.length },
          count: { p50: percentile(counts, 50), p95: percentile(counts, 95), max: Math.max(...counts), n: counts.length },
          rowsCountGap: { p50: percentile(gaps, 50), p95: percentile(gaps, 95), max: Math.max(...gaps) },
          violations: runs.flatMap((r) => r.violations.map((v) => `open ${r.open}: ${v}`)), slowNetwork: { timing: slowRun.timing, violations: slowRun.violations },
          opensTiming: runs.map((r) => ({ open: r.open, ...r.timing })),
        };
        writeResult(`sampler-${viewport.width}-${theme}.json`, { summary, runs, slowRun });
        console.log(`SAMPLER ${viewport.width} ${theme}: rows p50 ${summary.rows.p50} p95 ${summary.rows.p95} ms; count p50 ${summary.count.p50} p95 ${summary.count.p95} ms; gap p95 ${summary.rowsCountGap.p95} ms; violations ${summary.violations.length}; slow-network violations ${slowRun.violations.length}`);
        expect(rows.length, "issue rows shown on every open").toBe(opens);
        expect(counts.length, "change count shown on every open").toBe(opens);
        expect(summary.violations, "every sample of every open holds the invariants").toEqual([]);
        expect(slowRun.violations, "the slow-network open holds the invariants").toEqual([]);
      });
    });
  }
});

test.describe("Kubernetes Overview pending issue answer", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  for (const viewport of viewports) for (const theme of themes) {
    test.describe(`${viewport.width} ${theme}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      // The live issue answer is held 2 s in the browser (its body is not
      // changed), so the state between the Overview and the rows can be seen.
      test(`captures the tiles while the issue answer is pending ${viewport.width} ${theme}`, async ({ page }) => {
        test.setTimeout(120_000);
        await prepare(page, theme);
        await openApp(page, "/agent/kubernetes");
        await page.route((url) => url.pathname === "/api/admin/kubernetes/issues" && url.searchParams.get("broken") === "true", async (route) => {
          await new Promise((resolve) => setTimeout(resolve, 2000)); // testlint:allow the injected delay is the condition under test
          await route.continue();
        });
        await page.goto("/agent/kubernetes");
        const card = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
        await expect(card).toBeVisible({ timeout: 30_000 });
        await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
        await card.getByRole("link").first().click();
        const timeline = page.getByRole("region", { name: "Break timeline", exact: true });
        await expect(timeline.locator('[data-broken-count="loading"]')).toBeVisible({ timeout: 20_000 });
        await expect(page.locator('section[aria-label="Cluster health"] [data-count-state="loading"]').first()).toBeVisible();
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "issues-pending"), fullPage: true, animations: "disabled" });
        await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 60_000, polling: 200 });
        const rec = await page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "issues-landed"), fullPage: true, animations: "disabled" });
        const found = violations(rec);
        writeResult(`issues-pending-${viewport.width}-${theme}.json`, { timing: timing(rec), violations: found, recording: rec });
        expect(found, "the pending issue answer holds the invariants").toEqual([]);
      });
    });
  }
});

test.describe("Kubernetes Overview unknown authority", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  for (const [viewport, theme] of [[viewports[0], "dark"], [viewports[1], "light"]] as const) {
    test.describe(`${viewport.width} ${theme}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      // The first three live issue answers are given `authority: "unknown"`
      // (the state a server can be in just after a restart), so the checking
      // state lasts through the client's retries; later answers pass untouched.
      test(`shows checking access, never unknown ${viewport.width} ${theme}`, async ({ page }) => {
        test.setTimeout(120_000);
        await prepare(page, theme);
        await openApp(page, "/agent/kubernetes");
        let marked = 0;
        await page.route((url) => url.pathname === "/api/admin/kubernetes/issues" && url.searchParams.get("broken") === "true", async (route) => {
          if (marked >= 3) return route.continue();
          marked++;
          const response = await route.fetch();
          const json = await response.json();
          await route.fulfill({ response, json: { ...json, authority: "unknown" } });
        });
        await page.goto("/agent/kubernetes");
        const card = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
        await expect(card).toBeVisible({ timeout: 30_000 });
        await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
        await card.getByRole("link").first().click();
        await expect(page.locator("[data-checking-access]").first()).toBeVisible({ timeout: 20_000 });
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "authority-unknown-checking"), fullPage: true, animations: "disabled" });
        await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 60_000, polling: 200 });
        const rec = await page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
        const found = violations(rec);
        writeResult(`authority-unknown-${viewport.width}-${theme}.json`, { timing: timing(rec), violations: found, recording: rec });
        expect(marked, "the first issue answers carried unknown authority").toBe(3);
        expect(rec.answers.filter((a) => a.kind === "issues" && a.body?.authority === "unknown").length).toBe(3);
        expect(rec.firsts.checking, '"Checking access to stored data…" shown for unknown authority').toBeDefined();
        expect(found, "unknown authority never reads as unknown or unavailable").toEqual([]);
      });
    });
  }
});

test.describe("Kubernetes Overview cluster not answering the restore check", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  for (const [viewport, theme] of [[viewports[0], "dark"], [viewports[1], "light"]] as const) {
    test.describe(`${viewport.width} ${theme}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      // The first two overview and issue reads are answered the way the server
      // answers a restore check the cluster did not answer in time (503
      // connector_unreachable, Retry-After 1); later reads pass untouched.
      test(`shows the calm retry, never failure advice or unknown ${viewport.width} ${theme}`, async ({ page }) => {
        test.setTimeout(120_000);
        await prepare(page, theme);
        await openApp(page, "/agent/kubernetes");
        const answered: Record<string, number> = { overview: 0, issues: 0 };
        await page.route((url) => url.pathname === "/api/admin/kubernetes/overview" || (url.pathname === "/api/admin/kubernetes/issues" && url.searchParams.get("broken") === "true"), async (route) => {
          const kind = new URL(route.request().url()).pathname.endsWith("overview") ? "overview" : "issues";
          if (answered[kind] >= 2) return route.continue();
          answered[kind]++;
          await route.fulfill({ status: 503, headers: { "Retry-After": "1" }, json: { error: "The cluster did not respond.", code: "connector_unreachable", action: "Versus asks again in a second. If this continues, check that the cluster's API server is reachable from Versus.", retryable: true } });
        });
        await page.goto("/agent/kubernetes");
        const card = page.getByRole("article", { name: `Cluster ${cluster}`, exact: true });
        await expect(card).toBeVisible({ timeout: 30_000 });
        await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
        await card.getByRole("link").first().click();
        await expect(page.getByText("The cluster did not respond. Trying again…")).toBeVisible({ timeout: 20_000 });
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "cluster-retrying"), fullPage: true, animations: "disabled" });
        await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 60_000, polling: 200 });
        const rec = await page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
        const found = violations(rec);
        const reads = rec.answers.filter((a) => a.kind === "issues").sort((a, b) => a.sent - b.sent);
        const gaps = reads.slice(1).map((a, i) => Math.round(a.sent - reads[i].answered));
        writeResult(`cluster-retrying-${viewport.width}-${theme}.json`, { gaps, timing: timing(rec), violations: found, recording: rec });
        expect(answered).toEqual({ overview: 2, issues: 2 });
        expect(found, "the retry never reads as a failure or as unknown").toEqual([]);
        expect(Math.max(0, ...gaps), "each retry within 2 s").toBeLessThan(2000);
      });
    });
  }
});

test.describe("Kubernetes Overview keeps nothing in the browser", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  test.use({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
  test("after a full load and one live update, browser storage holds no Overview data", async ({ page }) => {
    test.setTimeout(240_000);
    await prepare(page, "dark");
    await openApp(page, "/agent/kubernetes");
    const rec = await openFromList(page);
    const loadedIssues = rec.answers.filter((a) => a.kind === "issues" || a.kind === "changes").length;
    // A live update: the commit feed refreshes the Overview reads on its own.
    const live = Date.now();
    await page.waitForFunction((before) => (window as unknown as { __ovl: Recording }).__ovl.answers.filter((a) => a.kind === "issues" || a.kind === "changes").length > before, loadedIssues, { timeout: 180_000, polling: 500 });
    const liveAfterMs = Date.now() - live;
    const names = (rec.answers.find((a) => a.kind === "issues" && a.body)?.body?.names as string[] | undefined) ?? [];
    const stored = await page.evaluate(async () => {
      const dump = (store: Storage) => Object.fromEntries(Array.from({ length: store.length }, (_, i) => store.key(i)!).map((key) => [key, store.getItem(key) ?? ""]));
      const databases = "databases" in indexedDB ? (await indexedDB.databases()).map((db) => db.name ?? "") : ["<indexedDB.databases unsupported>"];
      const cacheNames = "caches" in window ? await caches.keys() : [];
      return { local: dump(localStorage), session: dump(sessionStorage), databases, cacheNames };
    });
    writeResult("browser-storage.json", { liveAfterMs, names, stored });
    const markers = [cluster, ...names, "broken", "current_totals", "count_capped", "changes", "issues"].filter(Boolean);
    const leaks = [...Object.entries(stored.local).map(([k, v]) => ["localStorage", k, v]), ...Object.entries(stored.session).map(([k, v]) => ["sessionStorage", k, v])]
      .filter(([, key, value]) => markers.some((m) => key.includes(m) || value.includes(m)));
    expect(leaks, "no Overview data in localStorage or sessionStorage").toEqual([]);
    expect(stored.databases, "no IndexedDB database").toEqual([]);
    expect(stored.cacheNames, "no Cache Storage").toEqual([]);
  });
});

test.describe("Kubernetes Overview screen reader", () => {
  test.skip(!cluster, "E2E_KUBERNETES_OVERVIEW_CLUSTER not set: needs a live multi-cluster stack");
  for (const viewport of viewports) for (const theme of themes) {
    test.describe(`${viewport.width} ${theme}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      test(`announces state changes once and passes axe ${viewport.width} ${theme}`, async ({ page }) => {
        test.setTimeout(150_000);
        const axe = (process.env.E2E_AXE_SCRIPT ?? "").trim();
        test.skip(!axe || !fs.existsSync(axe), "E2E_AXE_SCRIPT not set");
        await prepare(page, theme);
        // Every change of a live region's text, from the click on.
        await page.addInitScript(() => {
          const log: Array<{ t: number; region: string; text: string }> = [];
          (window as unknown as { __live: typeof log }).__live = log;
          const seen = new Map<Element, string>();
          const scan = () => {
            for (const el of Array.from(document.querySelectorAll('[role="status"], [aria-live]:not([aria-live="off"]), [role="alert"]'))) {
              // What assistive technology reads: text outside aria-hidden subtrees.
              const spoken = (node: Node): string => node.nodeType === Node.TEXT_NODE ? node.textContent ?? ""
                : node instanceof Element && (node.getAttribute("aria-hidden") === "true" || getComputedStyle(node).display === "none") ? ""
                : Array.from(node.childNodes).map(spoken).join(" ");
              const text = spoken(el).replace(/\s+/g, " ").trim();
              if (seen.get(el) !== text) { seen.set(el, text); log.push({ t: Math.round(performance.now()), region: el.getAttribute("aria-label") || el.getAttribute("data-overview-counts") !== null && "overview-counts" || el.className.toString().slice(0, 40), text }); }
            }
          };
          new MutationObserver(scan).observe(document, { subtree: true, childList: true, characterData: true, attributes: true });
        });
        await openApp(page, "/agent/kubernetes");
        const rec = await openFromList(page);
        expect(rec.settledAt).toBeDefined();
        const settledAt = Date.now();
        // Watch the announcements for 35 s after settle (one 30 s refresh).
        await page.waitForTimeout(35_000); // testlint:allow a fixed watch window: the check is that nothing is announced in it
        const live = await page.evaluate(() => (window as unknown as { __live: Array<{ t: number; region: string; text: string }> }).__live);
        const counts = live.filter((entry) => entry.region === "overview-counts").map((entry) => entry.text);
        const ticking = live.filter((entry) => /\d+\s*s(econds?)? ago|\d+m ago/i.test(entry.text));
        const tickingRegions = [...new Set(ticking.map((entry) => entry.region))].filter((region) => ticking.filter((entry) => entry.region === region).length > 1);
        // The app's CSP forbids inline scripts, so axe is evaluated through the
        // debugging protocol instead of a script tag.
        await page.evaluate(fs.readFileSync(axe, "utf8"));
        const result = await page.evaluate(async () => {
          const run = (window as unknown as { axe: { run: (ctx: unknown, opts: unknown) => Promise<{ violations: Array<{ id: string; impact: string; help: string; nodes: Array<{ target: string[]; failureSummary?: string }> }> }> } }).axe.run;
          const out = await run({ include: [['section[aria-label="Cluster health"]'], ['section[aria-label="Break timeline"]']] }, { resultTypes: ["violations"] });
          return out.violations.map((v) => ({ id: v.id, impact: v.impact, help: v.help, nodes: v.nodes.map((n) => ({ target: n.target.join(" "), summary: n.failureSummary })) }));
        });
        writeResult(`screen-reader-${viewport.width}-${theme}.json`, { settledAt, counts, live, tickingRegions, axe: result });
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "after-refresh"), fullPage: true, animations: "disabled" });
        expect(counts[0] ?? "", "the counts region first says Loading").toMatch(/Loading/);
        expect(counts.at(-1) ?? "", "the counts region ends with both numbers").toMatch(/^Broken: [\d,+]+\. Changes in 60 min: [\d,+]+\.$/);
        // Each count is announced once as Loading, then once with its number:
        // no text repeats and no count goes back to Loading.
        expect(new Set(counts).size, "no announcement repeats").toBe(counts.length);
        for (const field of ["Broken", "Changes in 60 min"]) {
          const states = counts.map((text) => new RegExp(`${field}: ([^.]+)\\.`).exec(text)?.[1] ?? "");
          const firstNumber = states.findIndex((value) => value !== "Loading");
          expect(states.slice(firstNumber).every((value) => value !== "Loading"), `${field} never returns to Loading`).toBe(true);
        }
        expect(tickingRegions, "no live region ticks an age").toEqual([]);
        expect(result.filter((v) => ["serious", "critical"].includes(v.impact)), "no serious or critical axe violation in the two cards").toEqual([]);
      });
    });
  }
});

test.describe("Kubernetes Overview first visit after a restart", () => {
  test.skip(!cluster || process.env.E2E_KUBERNETES_OVERVIEW_RESTART !== "1", "E2E_KUBERNETES_OVERVIEW_RESTART not set: restarts the harness app");
  for (const viewport of viewports) {
    test.describe(`${viewport.width}`, () => {
      test.use({ viewport, deviceScaleFactor: 2 });
      test(`shows checking access, then data without a blind wait ${viewport.width}`, async ({ page, baseURL }, testInfo) => {
        test.setTimeout(300_000);
        test.skip(!harnessDir(), HARNESS_DIR_MISSING);
        const theme = viewport.width === 1440 ? "dark" : "light";
        await prepare(page, theme);
        await openApp(page, "/agent/kubernetes");
        await expect(page.getByRole("article", { name: `Cluster ${cluster}`, exact: true })).toBeVisible({ timeout: 30_000 });
        // The harness holds the cluster API, restarts the app and releases the
        // API 10 s after the new process answers, so the stored-data check runs.
        const logFile = path.join(process.env.HARNESS_LOG_DIR || harnessResultsDir(), `restart-${viewport.width}.log`);
        const out = fs.openSync(logFile, "a");
        const restart = spawn("bash", [harnessPath("tests", "kubernetes", "overview-first-load.sh"), "restart-visits", "1", cluster, "--hold-api", "10000"], { stdio: ["ignore", out, out], env: process.env });
        const exited = new Promise<number>((resolve) => restart.on("exit", (code) => resolve(code ?? -1)));
        const healthy = async () => { try { return (await fetch(`${baseURL}/healthz`, { signal: AbortSignal.timeout(1000) })).ok; } catch { return false; } };
        // The new process is up once /healthz answers after it failed, or after
        // the harness recorded the restart (a fast restart can slip between polls).
        const restarted = path.join(harnessResultsDir(), "restart.json");
        const before = fs.existsSync(restarted) ? fs.statSync(restarted).mtimeMs : 0;
        let sawDown = false;
        await expect.poll(async () => {
          const up = await healthy();
          sawDown ||= !up;
          const recorded = fs.existsSync(restarted) && fs.statSync(restarted).mtimeMs > before;
          return up && (sawDown || recorded);
        }, { timeout: 120_000, intervals: [50] }).toBe(true);
        // The cluster list stays open across the restart; the click comes as
        // soon as the new process answers, with no page reload in between.
        await page.evaluate(() => (window as unknown as { __ovlArm: () => void }).__ovlArm());
        await page.getByRole("article", { name: `Cluster ${cluster}`, exact: true }).getByRole("link").first().click();
        // If the cluster does not answer the restore check in time, the calm
        // retry state shows; capture it when it does.
        let calmShot = false;
        const calm = page.getByText("The cluster did not respond. Trying again…").waitFor({ timeout: 40_000 })
          .then(async () => { await page.screenshot({ path: capturePath(surface, viewport.width, theme, "after-restart-cluster-retrying"), fullPage: true, animations: "disabled" }); calmShot = true; })
          .catch(() => undefined);
        await expect(page.locator("[data-checking-access]").first()).toBeVisible({ timeout: 30_000 });
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "after-restart-checking-access"), fullPage: true, animations: "disabled" });
        await page.waitForFunction(() => (window as unknown as { __ovl: Recording }).__ovl.done, null, { timeout: 60_000, polling: 200 });
        const rec = await page.evaluate(() => (window as unknown as { __ovl: Recording }).__ovl);
        await Promise.race([calm, Promise.resolve()]);
        const code = await exited;
        expect(code, `restart driver exit (log ${logFile})`).toBe(0);
        await page.screenshot({ path: capturePath(surface, viewport.width, theme, "after-restart-settled"), fullPage: true, animations: "disabled" });
        const notReady = rec.answers.filter((a) => a.status === 503 && a.code === "inventory_not_ready");
        const firstData = rec.firsts.rows ?? Infinity;
        const firstIssuesOk = rec.answers.find((a) => a.kind === "issues" && a.status === 200);
        // From each issue answer to the next issue request: the client's own wait.
        const issueReads = rec.answers.filter((a) => a.kind === "issues").sort((a, b) => a.sent - b.sent);
        const waits = ["inventory_not_ready", "connector_unreachable"];
        const issueGaps = issueReads.slice(1).filter((_, i) => waits.includes(issueReads[i].code ?? "")).map((a) => a.sent - issueReads[issueReads.indexOf(a) - 1].answered);
        const codes = [...new Set(rec.answers.filter((a) => a.status >= 400).map((a) => `${a.kind}:${a.status}:${a.code}`))];
        const out2 = { calmShot, codes, timing: timing(rec), violations: violations(rec), notReady: notReady.map((a) => ({ kind: a.kind, sent: Math.round(a.sent), answered: Math.round(a.answered), retryAfter: a.retryAfter })), checkingFirst: rec.firsts.checking ?? null, firstIssuesOk: firstIssuesOk ? Math.round(firstIssuesOk.answered) : null, firstData, issueGaps: issueGaps.map(Math.round), recording: rec };
        writeResult(`after-restart-${viewport.width}-${testInfo.repeatEachIndex}.json`, out2);
        console.log(`RESTART ${viewport.width}: codes ${codes.join(",")}; not-ready answers ${notReady.length}; checking at ${out2.checkingFirst} ms; first issues 200 at ${out2.firstIssuesOk} ms; rows at ${firstData} ms; issue request gaps ${out2.issueGaps.join(",")} ms`);
        expect(notReady.length, "the stored-data check was exercised (503 inventory_not_ready)").toBeGreaterThan(0);
        expect(rec.firsts.checking, '"Checking access to stored data…" shown').toBeDefined();
        expect(out2.violations).toEqual([]);
        // The cards are drawn from the overview answer, so rows follow the later
        // of the first good issue answer and the first good overview answer.
        const firstOverviewOk = rec.answers.find((a) => a.kind === "overview" && a.status === 200)?.answered ?? Infinity;
        expect(firstData - Math.max(out2.firstIssuesOk ?? Infinity, firstOverviewOk), "rows follow the first good answers at once").toBeLessThan(500);
        expect(Math.max(0, ...issueGaps), "no blind 5 s wait between an issue answer and the next read").toBeLessThan(2000);
      });
    });
  }
});
