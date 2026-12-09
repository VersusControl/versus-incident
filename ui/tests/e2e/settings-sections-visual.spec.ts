import { expect, test, type Page, type Request } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { env, openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings, type AxeFinding } from "./support/axe";

// settings-sections-visual.spec.ts walks every Settings and Admin section as a
// user would, at desktop (1440) and phone (390) widths in the dark and light
// themes. For each section it captures the page, runs an axe scan of the
// section pane, and checks the phone rules: the page never scrolls sideways,
// form controls render at 16 px or more (iOS zooms smaller ones on focus), and
// a card's save footer never sits on top of a field. It also drives the
// section links (deep links, legacy ?tab= and #hash links, heading focus, the
// phone "Section" picker), the "Unsaved changes" cue with Save, the
// changed-in-another-session (409) notice, and the in-browser service pattern
// tester. Run it with `harness.sh e2e ui settings-sections-visual` against an
// Enterprise stack for the Admin sections; the OSS build covers Settings only.

const SETTINGS: { id: string; label: string }[] = [
  { id: "server", label: "Server" },
  { id: "count-window", label: "Incident counts" },
  { id: "service-health", label: "Service health" },
  { id: "channels", label: "Alert channels" },
  { id: "queues", label: "Queue listeners" },
  { id: "oncall", label: "On-call" },
  { id: "agent-runtime", label: "Runtime" },
  { id: "agent-sources", label: "Data sources" },
  { id: "agent-ai", label: "AI" },
  { id: "agent-patterns", label: "Pattern learning" },
  { id: "spike", label: "Spike baseline" },
  { id: "reports", label: "Incident report" },
];

const ADMIN: { id: string; label: string }[] = [
  { id: "mode", label: "Runtime mode" },
  { id: "ai", label: "AI provider" },
  { id: "channels", label: "Channels" },
  { id: "alert-fatigue", label: "Alert fatigue" },
  { id: "sso", label: "Identity providers" },
  { id: "members", label: "Members & roles" },
];

const VIEWPORTS = [
  { width: 1440, height: 900 },
  { width: 390, height: 844 },
] as const;

const heading = (page: Page) => page.locator("#settings-section-title");

function writeResult(name: string, data: unknown): void {
  const dir = path.join(harnessResultsDir(), "settings-sections-visual");
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, `${name}.json`), JSON.stringify(data, null, 2));
}

async function settle(page: Page): Promise<void> {
  const pane = page.locator('section[aria-labelledby="settings-section-title"]');
  await expect(pane).toBeVisible();
  await expect(pane.locator('[role="status"][aria-label^="Loading"]')).toHaveCount(0, { timeout: 20_000 });
  await expect(pane.getByText(/^Loading…?$/)).toHaveCount(0, { timeout: 20_000 });
  await page.mouse.move(0, 0);
}

// phoneProblems returns the S5 and S11 breaches visible in the section pane.
async function phoneProblems(page: Page) {
  return page.evaluate(() => {
    const pane = document.querySelector('section[aria-labelledby="settings-section-title"]');
    if (!pane) return { smallControls: ["no pane"], coveredFields: [], stickyFooters: [] };
    const visible = (el: Element) => {
      const r = el.getBoundingClientRect();
      const s = getComputedStyle(el);
      return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none";
    };
    const controls = [...pane.querySelectorAll("input, select, textarea")].filter((el) => {
      const t = (el as HTMLInputElement).type;
      return visible(el) && !["checkbox", "radio", "hidden", "range", "file"].includes(t);
    });
    const name = (el: Element) => el.id || el.getAttribute("aria-label") || el.getAttribute("name") || el.tagName.toLowerCase();
    const smallControls = controls
      .map((el) => ({ el, size: parseFloat(getComputedStyle(el).fontSize) }))
      .filter((c) => c.size < 16)
      .map((c) => `${name(c.el)}: ${c.size}px`);
    const footers = [...pane.querySelectorAll('[class*="lg:sticky"]')].filter(visible);
    const stickyFooters = footers.filter((f) => getComputedStyle(f).position === "sticky").map((f) => f.className.slice(0, 60));
    const coveredFields: string[] = [];
    for (const f of footers) {
      const fr = f.getBoundingClientRect();
      for (const el of controls) {
        if (f.contains(el)) continue;
        const r = el.getBoundingClientRect();
        if (r.left < fr.right && r.right > fr.left && r.top < fr.bottom && r.bottom > fr.top) coveredFields.push(name(el));
      }
    }
    return { smallControls, coveredFields, stickyFooters };
  });
}

// captureWhole grows the viewport to the inner scroller's height (the app
// scrolls inside <main>, so a full-page screenshot stops at the fold), takes
// the capture from the top, and restores the viewport.
async function captureWhole(page: Page, file: string, vp: { width: number; height: number }): Promise<void> {
  const extra = await page.evaluate(() => {
    const main = document.querySelector("main");
    if (!main) return 0;
    main.scrollTo({ top: 0 });
    return Math.max(0, main.scrollHeight - main.clientHeight);
  });
  if (extra > 0) await page.setViewportSize({ width: vp.width, height: vp.height + extra });
  await page.mouse.move(0, 0);
  await page.screenshot({ path: file, animations: "disabled" });
  if (extra > 0) await page.setViewportSize(vp);
}

async function walk(page: Page, base: "/settings" | "/admin", sections: { id: string; label: string }[], theme: "dark" | "light", vp: { width: number; height: number }) {
  const report: Record<string, unknown> = {};
  const scan = axeScript() !== "";
  const axeFailures: string[] = [];
  const layoutFailures: string[] = [];
  for (const s of sections) {
    await page.goto(`${base}?section=${s.id}`);
    await expect(heading(page)).toHaveText(s.label, { timeout: 20_000 });
    await settle(page);
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    const surface = `${base.slice(1)}-${s.id}`;
    const entry: Record<string, unknown> = { overflow };
    if (overflow > 0) layoutFailures.push(`${s.id}: page scrolls sideways by ${overflow}px`);
    if (vp.width < 1024) {
      const p = await phoneProblems(page);
      entry.phone = p;
      for (const c of p.smallControls) layoutFailures.push(`${s.id}: control under 16px (${c})`);
      for (const c of p.coveredFields) layoutFailures.push(`${s.id}: footer covers ${c}`);
      for (const c of p.stickyFooters) layoutFailures.push(`${s.id}: footer is sticky on a phone (${c})`);
    }
    await captureWhole(page, capturePath(surface, vp.width, theme, "default"), vp);
    if (scan) {
      const findings: AxeFinding[] = await seriousAxeFindings(page, 'section[aria-labelledby="settings-section-title"]');
      entry.axe = findings;
      for (const f of findings) axeFailures.push(`${s.id}: ${f.id} (${f.impact}) ${f.nodes.map((n) => n.target).join(", ")}`);
    }
    report[s.id] = entry;
  }
  if (scan) {
    const page_ = await seriousAxeFindings(page);
    report["_whole_page_last_section"] = page_;
  }
  writeResult(`${base.slice(1)}-${vp.width}-${theme}`, report);
  expect.soft(layoutFailures, "layout rules").toEqual([]);
  if (scan) expect.soft(axeFailures, "serious/critical axe findings").toEqual([]);
  else test.info().annotations.push({ type: "skipped-check", description: AXE_MISSING });
}

for (const theme of ["dark", "light"] as const) {
  for (const vp of VIEWPORTS) {
    test.describe(`every section ${vp.width} ${theme}`, () => {
      test.use({ viewport: vp });
      test.beforeEach(async ({ page }) => {
        await page.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
      });

      test(`settings ${vp.width} ${theme}`, async ({ page }) => {
        test.setTimeout(240_000);
        await openApp(page, "/settings");
        await walk(page, "/settings", SETTINGS, theme, vp);
      });

      test(`admin ${vp.width} ${theme}`, async ({ page }) => {
        test.skip(!env.licensed, "Admin controls need a licensed Enterprise scenario");
        test.setTimeout(180_000);
        await openApp(page, "/admin");
        await walk(page, "/admin", ADMIN, theme, vp);
      });
    });
  }
}

test.describe("section links and focus", () => {
  test("deep links, legacy links, heading focus", async ({ page }) => {
    await openApp(page, "/settings?section=reports");
    await expect(heading(page)).toHaveText("Incident report");
    const nav = page.getByRole("navigation", { name: "Settings sections" });
    await nav.getByRole("link", { name: "Spike baseline" }).click();
    await expect(page).toHaveURL(/[?&]section=spike\b/);
    await expect(heading(page)).toHaveText("Spike baseline");
    await expect(heading(page)).toBeFocused();
    for (const [tab, id, label] of [
      ["tuning", "service-health", "Service health"],
      ["alerting", "channels", "Alert channels"],
      ["agent", "agent-sources", "Data sources"],
    ] as const) {
      await page.goto(`/settings?tab=${tab}`);
      await expect(page).toHaveURL(new RegExp(`[?&]section=${id}\\b`));
      await expect(heading(page)).toHaveText(label);
    }
    await page.goto("/settings?section=does-not-exist");
    await expect(heading(page)).toHaveText("Server");
    // Keyboard: the nav links are reachable and Enter opens the section.
    await nav.getByRole("link", { name: "On-call" }).focus();
    await page.keyboard.press("Enter");
    await expect(heading(page)).toHaveText("On-call");
    await expect(heading(page)).toBeFocused();
    if (env.licensed) {
      await page.goto("/admin#alert-fatigue-settings");
      await expect(page).toHaveURL(/[?&]section=alert-fatigue\b/);
      await expect(heading(page)).toHaveText("Alert fatigue");
    }
  });

  test("phone Section picker", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await openApp(page, "/settings?section=server");
    const picker = page.getByLabel("Section", { exact: true });
    await expect(picker).toBeVisible();
    const size = await picker.evaluate((el) => parseFloat(getComputedStyle(el).fontSize));
    expect(size).toBeGreaterThanOrEqual(16);
    await picker.selectOption("agent-patterns");
    await expect(page).toHaveURL(/[?&]section=agent-patterns\b/);
    await expect(heading(page)).toHaveText("Pattern learning");
    await page.screenshot({ path: capturePath("settings-section-picker", 390, "dark", "agent-patterns"), animations: "disabled" });
  });
});

test.describe("editing", () => {
  test.use({ viewport: { width: 1440, height: 900 } });
  test("Incident counts: unsaved cue, Save, cue clears, value persists", async ({ page }) => {
    await openApp(page, "/settings?section=count-window");
    await settle(page);
    const select = page.getByLabel("Count incidents from");
    const original = await select.inputValue();
    const values = await select.locator("option").evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value));
    const other = values.find((v) => v !== original)!;
    const cue = page.getByTestId("settings-unsaved");
    await expect(cue).toHaveCount(0);
    await select.selectOption(other);
    await expect(cue).toBeVisible();
    await page.screenshot({ path: capturePath("settings-count-window", 1440, "dark", "unsaved"), animations: "disabled" });
    // Back to the stored value: nothing left to save.
    await select.selectOption(original);
    await expect(cue).toHaveCount(0);
    await select.selectOption(other);
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Count window saved")).toBeVisible();
    await expect(cue).toHaveCount(0);
    await page.screenshot({ path: capturePath("settings-count-window", 1440, "dark", "saved"), animations: "disabled" });
    await page.reload();
    await settle(page);
    await expect(page.getByLabel("Count incidents from")).toHaveValue(other);
    // Restore.
    await page.getByLabel("Count incidents from").selectOption(original);
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Count window saved")).toBeVisible();
  });

  test("Service health: a save after another session's save shows the 409 notice and Reload recovers", async ({ page, context }) => {
    test.setTimeout(90_000);
    await openApp(page, "/settings?section=service-health");
    await settle(page);
    const interval = page.locator("#service-health-interval");
    const windowField = page.locator("#service-health-window");
    const original = { interval: await interval.inputValue(), window: await windowField.inputValue() };
    test.skip((await interval.count()) === 0, "Service health is read-only for this session");

    // A second tab saves first.
    const other = await context.newPage();
    await other.goto("/settings?section=service-health");
    await settle(other);
    const otherInterval = String(Number(original.interval) === 45 ? 50 : 45);
    await other.locator("#service-health-interval").fill(otherInterval);
    await expect(other.getByTestId("settings-unsaved")).toBeVisible();
    await other.getByRole("button", { name: "Save", exact: true }).click();
    await expect(other.getByText("Service Health Timing saved")).toBeVisible();
    await other.close();

    // This tab still holds the old revision.
    const staleWindow = String(Number(original.window) === 600 ? 660 : 600);
    await windowField.fill(staleWindow);
    await expect(page.getByTestId("settings-unsaved")).toBeVisible();
    const conflictResp = page.waitForResponse((r) => r.url().includes("/api/agent/service-health/settings") && r.request().method() !== "GET");
    await page.getByRole("button", { name: "Save", exact: true }).click();
    expect((await conflictResp).status()).toBe(409);
    const conflict = page.getByTestId("settings-conflict");
    await expect(conflict).toContainText("Changed in another session.");
    await expect(page.getByText("Service Health Timing saved")).toHaveCount(0);
    await page.screenshot({ path: capturePath("settings-service-health", 1440, "dark", "conflict"), animations: "disabled" });
    await page.setViewportSize({ width: 390, height: 844 });
    await captureWhole(page, capturePath("settings-service-health", 390, "dark", "conflict"), { width: 390, height: 844 });
    await page.setViewportSize({ width: 1440, height: 900 });
    await conflict.getByRole("button", { name: "Reload" }).click();
    await expect(conflict).toHaveCount(0);
    await expect(interval).toHaveValue(otherInterval);
    await expect(windowField).toHaveValue(original.window);
    await expect(page.getByTestId("settings-unsaved")).toHaveCount(0);

    // Restore.
    await interval.fill(original.interval);
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Service Health Timing saved").first()).toBeVisible();
    await expect(interval).toHaveValue(original.interval);
  });
});

test.describe("service pattern tester", () => {
  const SAMPLE = '2026-12-08T09:14:03Z node-7 checkout[4127]: level=error svc=checkout msg="payment timeout"';
  const NO_MATCH = "plain text with no service marker at all";

  for (const vp of VIEWPORTS) {
    test(`runs in the browser with the default patterns, ${vp.width}`, async ({ page }) => {
      await page.setViewportSize(vp);
      await openApp(page, "/settings?section=agent-patterns");
      await settle(page);
      const card = page.locator(".card").filter({ has: page.getByText("Service patterns", { exact: true }) });
      await expect(card).toBeVisible();
      const rows = card.getByTestId("service-pattern-row");
      const patterns = await rows.locator("code").allInnerTexts();
      writeResult(`tester-patterns-${vp.width}`, patterns);
      expect(patterns.length).toBeGreaterThan(0);

      const sent: string[] = [];
      const carried: string[] = [];
      const onRequest = (r: Request) => {
        const line = `${r.method()} ${r.url()}`;
        sent.push(line);
        const body = r.postData() ?? "";
        const where = decodeURIComponent(r.url()) + body;
        if (where.includes("payment timeout") || where.includes("checkout[4127]") || where.includes("no service marker")) carried.push(line);
      };
      const input = card.getByLabel("Try a log line");
      await input.fill(SAMPLE);
      page.on("request", onRequest);
      await card.getByRole("button", { name: "Test patterns" }).click();
      const result = card.getByRole("status");
      await expect(result).toContainText(/Service: \S+/);
      const text = (await result.innerText()).replace(/\s+/g, " ");
      const outcomes = (await rows.allInnerTexts()).map((t) => t.replace(/\s+/g, " "));
      await captureWhole(page, capturePath("settings-pattern-tester", vp.width, "dark", "match"), vp);

      await input.fill(NO_MATCH);
      await card.getByRole("button", { name: "Test patterns" }).click();
      await expect(result).toContainText("Service: _unknown");
      await expect(result).toContainText("no pattern matched");
      const noMatch = (await result.innerText()).replace(/\s+/g, " ");
      const noMatchOutcomes = (await rows.allInnerTexts()).map((t) => t.replace(/\s+/g, " "));
      await captureWhole(page, capturePath("settings-pattern-tester", vp.width, "dark", "no-match"), vp);
      // Give any stray request time to show, then stop listening.
      await page.waitForTimeout(1500); // testlint:allow observe that no request follows the click
      page.off("request", onRequest);
      // The pasted line never reaches the URL or storage either.
      const leaks = await page.evaluate((needle) => ({
        url: location.href.includes("checkout%5B") || location.href.includes(needle),
        local: Object.values({ ...localStorage }).some((v) => String(v).includes(needle)),
        session: Object.values({ ...sessionStorage }).some((v) => String(v).includes(needle)),
      }), "payment timeout");
      writeResult(`tester-${vp.width}`, { match: text, outcomes, noMatch, noMatchOutcomes, requestsAfterTest: sent, carried, leaks });
      expect(text).toMatch(/Service: checkout found by pattern \d+/);
      expect(carried, "no request carries the tested line").toEqual([]);
      expect(sent.filter((r) => !/\/api\/(agent\/kubernetes|admin\/kubernetes|incidents\/count|agent\/status)/.test(r)), "pressing Test sends no request of its own").toEqual([]);
      expect(leaks).toEqual({ url: false, local: false, session: false });
    });
  }
});

// A non-admin session. The harness has no second sign-in (its SSO fixture
// needs a real identity provider), so this case is a fixture: the real session
// response with its role changed to viewer. It proves what the UI renders for a
// viewer; the server's own refusal of a viewer's write is not exercised here.
test.describe("non-admin on Enterprise (viewer role fixture)", () => {
  for (const theme of ["dark", "light"] as const) {
    for (const vp of VIEWPORTS) {
      test(`Service health is read-only and Admin sections do not edit, ${vp.width} ${theme}`, async ({ page }) => {
        test.skip(!env.licensed, "the role gate needs a licensed Enterprise scenario");
        test.setTimeout(120_000);
        await page.setViewportSize(vp);
        await page.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
        await page.route(/\/enterprise\/api\/sso\/[^/]+\/session(\?|$)/, async (route) => {
          const response = await route.fetch();
          const body = await response.json();
          await route.fulfill({ response, json: { ...body, role: "viewer" } });
        });
        await openApp(page, "/settings?section=service-health");
        await settle(page);
        await expect(page.getByText("Read only", { exact: true })).toBeVisible();
        await expect(page.getByTestId("admin-access-notice")).toBeVisible();
        await expect(page.locator("#service-health-interval")).toHaveCount(0);
        await expect(page.getByRole("button", { name: "Save", exact: true })).toHaveCount(0);
        await captureWhole(page, capturePath("settings-service-health", vp.width, theme, "viewer"), vp);
        const report: Record<string, unknown> = {};
        if (axeScript() !== "") report["service-health"] = await seriousAxeFindings(page, 'section[aria-labelledby="settings-section-title"]');
        for (const s of ADMIN) {
          await page.goto(`/admin?section=${s.id}`);
          await expect(heading(page)).toHaveText(s.label, { timeout: 20_000 });
          await settle(page);
          const pane = page.locator('section[aria-labelledby="settings-section-title"]');
          const enabledSaves = await pane.getByRole("button", { name: /^(Save|Apply|Add|Clear override)/ }).evaluateAll(
            (els) => els.filter((e) => !(e as HTMLButtonElement).disabled).map((e) => e.textContent?.trim() ?? ""),
          );
          const notices = await pane.getByTestId("admin-access-notice").count();
          await captureWhole(page, capturePath(`admin-${s.id}`, vp.width, theme, "viewer"), vp);
          const entry: Record<string, unknown> = { enabledSaves, notices };
          if (axeScript() !== "") entry.axe = await seriousAxeFindings(page, 'section[aria-labelledby="settings-section-title"]');
          report[s.id] = entry;
          expect.soft(enabledSaves, `${s.id}: no enabled write action for a viewer`).toEqual([]);
        }
        writeResult(`viewer-${vp.width}-${theme}`, report);
      });
    }
  }
});

// Alert fatigue with correlation on: the populated card (window field and
// Apply) in both themes and on a phone. The switch saves on change, so the
// case turns it back off at the end.
test.describe("admin alert fatigue with correlation on", () => {
  test("correlation card populated, then restored", async ({ page }) => {
    test.skip(!env.licensed, "Admin controls need a licensed Enterprise scenario");
    test.setTimeout(120_000);
    await page.setViewportSize({ width: 1440, height: 900 });
    await openApp(page, "/admin?section=alert-fatigue");
    await settle(page);
    const toggle = page.getByRole("switch", { name: /Same-service correlation/ }).or(page.getByLabel(/Same-service correlation/)).first();
    await expect(toggle).toBeVisible();
    const wasOn = (await toggle.getAttribute("aria-checked")) === "true" || (await toggle.isChecked().catch(() => false));
    if (!wasOn) await toggle.click();
    await expect.poll(async () => (await toggle.getAttribute("aria-checked")) === "true" || (await toggle.isChecked().catch(() => false))).toBe(true);
    await settle(page);
    const trackOf = () => toggle.locator("span").first().evaluate((e) => getComputedStyle(e).backgroundColor);
    const tracks: Record<string, string> = {};
    for (const theme of ["dark", "light"] as const) {
      await page.evaluate((t) => {
        localStorage.setItem("versus.theme", t);
        if (t === "light") document.documentElement.setAttribute("data-theme", "light");
        else document.documentElement.removeAttribute("data-theme");
      }, theme);
      // The track animates its colour; read it once it has settled.
      const want = theme === "dark" ? "rgb(59, 130, 246)" : "rgb(37, 99, 235)";
      await expect.poll(trackOf, { timeout: 5_000 }).toBe(want).catch(() => undefined);
      tracks[theme] = await trackOf();
      await captureWhole(page, capturePath("admin-alert-fatigue", 1440, theme, "correlation-on"), { width: 1440, height: 900 });
    }
    await page.setViewportSize({ width: 390, height: 844 });
    await captureWhole(page, capturePath("admin-alert-fatigue", 390, "light", "correlation-on"), { width: 390, height: 844 });
    const p = await phoneProblems(page);
    const findings = axeScript() !== "" ? await seriousAxeFindings(page, 'section[aria-labelledby="settings-section-title"]') : AXE_MISSING;
    writeResult("alert-fatigue-correlation-on", { phone: p, axe: findings, tracks });
    await page.setViewportSize({ width: 1440, height: 900 });
    if (!wasOn) {
      await toggle.click();
      await expect.poll(async () => (await toggle.getAttribute("aria-checked")) === "true" || (await toggle.isChecked().catch(() => false))).toBe(false);
    }
    expect(tracks, "an on switch has the blue track").toEqual({ dark: "rgb(59, 130, 246)", light: "rgb(37, 99, 235)" });
    expect(p.smallControls).toEqual([]);
    expect(p.coveredFields).toEqual([]);
    if (Array.isArray(findings)) expect(findings).toEqual([]);
  });
});

// A channel Save the server refuses (Slack enabled with no token or channel
// ID): the user must see why, and the card must not claim the channel is on.
test.describe("admin channel save refused", () => {
  test("Slack enable without credentials shows the server's reason", async ({ page }) => {
    test.skip(!env.licensed, "Admin controls need a licensed Enterprise scenario");
    await page.setViewportSize({ width: 1440, height: 900 });
    await openApp(page, "/admin?section=channels");
    await settle(page);
    await page.getByRole("tab", { name: /slack/i }).click();
    const toggle = page.getByTestId("channel-enable-toggle-slack");
    await expect(toggle).toHaveAttribute("aria-checked", "false");
    const card = page.getByRole("region", { name: "Slack", exact: true });
    await toggle.click();
    await expect(toggle).toHaveAttribute("aria-checked", "true");
    const trackColour = () => toggle.locator("span").first().evaluate((e) => getComputedStyle(e).backgroundColor);
    // The track animates its colour; read it once it has settled.
    await expect.poll(trackColour, { timeout: 5_000 }).toBe("rgb(59, 130, 246)").catch(() => undefined);
    const track = await trackColour();
    await page.screenshot({ path: capturePath("admin-channels-slack", 1440, "dark", "switch-on-unsaved"), animations: "disabled" });
    const resp = page.waitForResponse((r) => r.url().includes("/enterprise/api/agent/channel-settings/slack") && r.request().method() === "PUT");
    await card.getByRole("button", { name: /^save$/i }).click();
    const status = (await resp).status();
    const toast = page.getByText("Couldn't save Slack");
    await expect(toast).toBeVisible();
    const seen = [(await toast.locator("xpath=..").innerText()).replace(/\s+/g, " ")];
    await page.screenshot({ path: capturePath("admin-channels-slack", 1440, "dark", "save-refused"), animations: "disabled" });
    const header = (await card.locator(".card-header, header").first().innerText().catch(() => "")).replace(/\s+/g, " ");
    await page.reload();
    await settle(page);
    await page.getByRole("tab", { name: /slack/i }).click();
    const afterReload = await page.getByTestId("channel-enable-toggle-slack").getAttribute("aria-checked");
    writeResult("admin-channel-save-refused", { status, track, messages: seen, headerAfterSave: header, toggleAfterReload: afterReload });
    expect(track, "the on switch has the blue track").toBe("rgb(59, 130, 246)");
    expect(status).toBe(400);
    expect(seen.join(" | "), "the refusal reason is shown").toMatch(/missing|required|token|channel id|couldn|failed|error/i);
  });
});

// Community build (Enterprise binary without a license, or OSS): every Admin
// section keeps its card and shows the locked Enterprise body inside it.
test.describe("admin on a community build", () => {
  for (const theme of ["dark", "light"] as const) {
    for (const vp of VIEWPORTS) {
      test(`every Admin section shows the lock inside its card, ${vp.width} ${theme}`, async ({ page }) => {
        test.skip(env.licensed, "the community lock needs an unlicensed build");
        test.setTimeout(120_000);
        await page.setViewportSize(vp);
        await page.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
        await openApp(page, "/admin");
        const report: Record<string, unknown> = {};
        const failures: string[] = [];
        for (const s of ADMIN) {
          await page.goto(`/admin?section=${s.id}`);
          await expect(heading(page)).toHaveText(s.label, { timeout: 20_000 });
          await settle(page);
          const pane = page.locator('section[aria-labelledby="settings-section-title"]');
          const locks = pane.getByTestId("enterprise-locked");
          await expect(locks.first()).toBeVisible();
          const inCard = await locks.evaluateAll((els) => els.map((e) => Boolean(e.closest(".card"))));
          const errors = await pane.getByRole("alert").allInnerTexts();
          const editable = await pane.locator("input:not([type=hidden]):not([disabled]), select:not([disabled]), textarea:not([disabled])").count();
          await captureWhole(page, capturePath(`admin-${s.id}`, vp.width, theme, "community"), vp);
          const entry: Record<string, unknown> = { locks: inCard.length, inCard, errors, editable };
          if (axeScript() !== "") entry.axe = await seriousAxeFindings(page, 'section[aria-labelledby="settings-section-title"]');
          if (vp.width < 1024) entry.phone = await phoneProblems(page);
          report[s.id] = entry;
          if (inCard.some((v) => !v)) failures.push(`${s.id}: lock outside its card`);
          if (errors.length) failures.push(`${s.id}: error shown instead of the lock: ${errors.join(" / ")}`);
          if (editable) failures.push(`${s.id}: ${editable} editable controls on a community build`);
          if (Array.isArray(entry.axe) && entry.axe.length) failures.push(`${s.id}: axe ${(entry.axe as AxeFinding[]).map((f) => f.id).join(",")}`);
        }
        writeResult(`community-${vp.width}-${theme}`, report);
        expect(failures).toEqual([]);
      });
    }
  }
});

// Read-only yes/no values read On/Off, never raw true/false, including values
// the API sends as strings.
test.describe("read-only yes/no values", () => {
  for (const id of ["channels", "queues", "agent-sources", "oncall", "agent-runtime"]) {
    test(`${id} shows On/Off, not true/false`, async ({ page }) => {
      await openApp(page, `/settings?section=${id}`);
      await settle(page);
      const pane = page.locator('section[aria-labelledby="settings-section-title"]');
      const raw = await pane.locator("*").evaluateAll((els) =>
        els.filter((e) => e.children.length === 0 && /^(true|false)$/i.test((e.textContent ?? "").trim())).map((e) => e.parentElement?.textContent?.trim().slice(0, 60) ?? ""),
      );
      const onOff = await pane.getByText(/^(On|Off)$/).count();
      writeResult(`yes-no-${id}`, { raw, onOff });
      expect(raw).toEqual([]);
    });
  }
});
