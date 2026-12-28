import { expect, test, type Locator, type Page } from "@playwright/test";
import { openApp } from "./helpers";
import { capturePath } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings } from "./support/axe";

// The cluster settings gear and its Log capture card, driven like a user
// against a running licensed server and the fake Kubernetes API, with the
// Loki and Elasticsearch linked log sources configured. The suite writes the
// cluster's agent settings, so it is opt-in. The "missing" phase runs after the
// server restarts without the source the first phase left linked.

const themes = ["dark", "light"] as const;
const viewport = { width: 1440, height: 900 };
const dotSeparator = /[·•∙]| \. /;
const surface = "kubernetes-cluster-settings";
const phase = process.env.E2E_CLUSTER_SETTINGS_PHASE ?? "sources";
const delayName = "Wait for logs (seconds)";
const delayError = "Enter a whole number from 0 to 3600, or leave empty.";

type Settings = {
  learning: { logs: boolean; events: boolean; metrics: boolean; traces: boolean; scope: { include: string[]; exclude: string[] } };
  break_logs: { linked_source: string; ingest_delay?: number; fields: Record<string, Record<string, string>> };
  sources: Array<{ name: string; health: string }>;
  can_write: boolean;
  linked_source_missing: boolean;
};

async function stored(page: Page): Promise<Settings> {
  const response = await page.request.get("/api/admin/kubernetes/agent-settings");
  expect(response.status()).toBe(200);
  return response.json() as Promise<Settings>;
}

async function open(page: Page, theme: (typeof themes)[number], view: "agent" | "settings") {
  await page.setViewportSize(viewport);
  await page.emulateMedia({ colorScheme: theme });
  await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  await openApp(page, `/agent/kubernetes?view=${view}`);
  await expect(page.getByRole("tablist", { name: "Kubernetes views" })).toBeVisible();
}

function settingsView(page: Page) {
  return page.getByRole("region", { name: "Cluster settings", exact: true });
}

function card(page: Page) {
  return settingsView(page).getByRole("region", { name: "Log capture at break" });
}

/** The picker's trigger: the button that shows the selected source. */
function picker(page: Page) {
  return card(page).locator("button[aria-controls]");
}

async function pick(page: Page, name: "None" | string) {
  await picker(page).click();
  const list = page.locator('[aria-label="Configured log sources"]');
  await expect(list).toBeVisible();
  if (name === "None") await list.getByRole("button", { name: /^None/ }).click();
  else await list.getByRole("button", { name: new RegExp(`^${name}\\b`) }).click();
  await expect(list).toHaveCount(0);
}

async function savedNote(page: Page) {
  await expect(page.getByRole("status").filter({ hasText: "Log capture saved." })).toHaveCount(1);
}

async function noDots(region: Locator) {
  expect.soft(await region.innerText(), "no dot separators in the rendered text").not.toMatch(dotSeparator);
}

async function shot(target: Locator | Page, theme: string, state: string) {
  await target.screenshot({ path: capturePath(surface, "desktop", theme, state), animations: "disabled" });
}

async function axe(page: Page, scope: string) {
  if (!axeScript()) { test.info().annotations.push({ type: "skip", description: AXE_MISSING }); return; }
  const findings = await seriousAxeFindings(page, scope);
  await test.info().attach(`axe-${scope}`, { body: JSON.stringify(findings, null, 2), contentType: "application/json" });
  expect.soft(findings, `serious or critical axe findings in ${scope}`).toEqual([]);
}

test.describe("Kubernetes cluster settings on a live server", () => {
  test.skip(process.env.E2E_CLUSTER_SETTINGS_LIVE !== "1", "opt-in: writes the cluster's agent settings on the running server");
  test.skip(process.env.E2E_KUBERNETES_BACKEND !== "fake" || process.env.E2E_LICENSED !== "1", "requires the licensed server with the fake Kubernetes API");
  test.describe.configure({ mode: "serial" });
  test.use({ deviceScaleFactor: 2 });

  test.describe("with the linked log sources configured", () => {
    test.skip(phase !== "sources", "runs in the sources phase");

    test("starts from no linked source and no delay", async ({ page }) => {
      await open(page, "dark", "settings");
      const settings = await stored(page);
      const put = await page.request.put("/api/admin/kubernetes/agent-settings", { data: { break_logs: { linked_source: "", fields: settings.break_logs.fields } }, headers: { Origin: new URL(page.url()).origin } });
      expect(put.status(), await put.text()).toBe(200);
      expect((await stored(page)).break_logs).not.toHaveProperty("ingest_delay");
    });

    for (const theme of themes) {
      test(`gear by keyboard and pointer, tooltip and tab order ${theme}`, async ({ page }) => {
        await open(page, theme, "agent");
        const rail = page.getByRole("tablist", { name: "Kubernetes views" });
        const gear = rail.getByRole("tab", { name: "Cluster settings" });
        const agentTab = rail.getByRole("tab", { name: "Agent", exact: true });
        const overview = rail.getByRole("tab", { name: "Overview", exact: true });
        await expect(rail.getByRole("tab").last()).toHaveAccessibleName("Cluster settings");
        await expect(agentTab).toHaveAttribute("aria-selected", "true");
        await expect(page.getByRole("region", { name: "Kubernetes Agent", exact: true })).toBeVisible();
        await shot(rail, theme, "gear-inactive");
        await gear.hover();
        await expect(page.getByRole("tooltip")).toHaveText("Settings");
        await shot(page, theme, "gear-hovered");
        await page.mouse.move(0, 0);
        await expect(page.getByRole("tooltip")).toHaveCount(0);

        // Tab reaches the selected tab of the rail (roving focus), then the arrow keys move through it.
        await page.locator("body").click({ position: { x: 5, y: 5 } });
        let reached = false;
        for (let i = 0; i < 60 && !reached; i++) {
          await page.keyboard.press("Tab");
          reached = await agentTab.evaluate((el) => el === document.activeElement);
        }
        expect(reached, "Tab reaches the selected Agent tab").toBe(true);
        await page.keyboard.press("ArrowRight");
        await expect(gear).toBeFocused();
        await expect(gear).toHaveAttribute("aria-selected", "true");
        await expect(page).toHaveURL(/[?&]view=settings(&|$)/);
        await expect(page.getByRole("tooltip")).toHaveText("Settings");
        await expect(settingsView(page).getByRole("heading", { level: 2 })).toHaveText("Settings");
        await shot(page, theme, "gear-focused");
        // Wraps to Overview, and back to the gear once Overview has opened.
        await page.keyboard.press("ArrowRight");
        await expect(overview).toBeFocused();
        await expect(overview).toHaveAttribute("aria-selected", "true");
        await expect(page).not.toHaveURL(/[?&]view=settings(&|$)/);
        await page.keyboard.press("ArrowLeft");
        await expect.soft(gear, "ArrowLeft on Overview wraps to the gear").toBeFocused();
        await expect.soft(gear).toHaveAttribute("aria-selected", "true");
        await test.info().attach("after-arrow-left", { body: JSON.stringify({ url: page.url(), focused: await page.evaluate(() => document.activeElement?.getAttribute("aria-label") ?? document.activeElement?.textContent ?? "") }), contentType: "application/json" });
        // A fast user: Agent, then right, right, left without waiting for each view to open.
        await agentTab.click();
        await expect(agentTab).toHaveAttribute("aria-selected", "true");
        await agentTab.focus();
        await page.keyboard.press("ArrowRight");
        await expect(gear).toBeFocused();
        await page.keyboard.press("ArrowRight");
        await expect(overview).toBeFocused();
        await page.keyboard.press("ArrowLeft");
        await expect.soft(gear, "fast keys: ArrowLeft on Overview wraps to the gear").toBeFocused();
        await test.info().attach("fast-arrow-left", { body: JSON.stringify({ url: page.url(), focused: await page.evaluate(() => document.activeElement?.getAttribute("aria-label") ?? document.activeElement?.textContent ?? "") }), contentType: "application/json" });
        // Clicking the gear opens the same view; Tab from the gear leaves the rail.
        await gear.click();
        await expect(gear).toHaveAttribute("aria-selected", "true");
        await page.keyboard.press("Tab");
        expect(await page.evaluate(() => document.activeElement?.closest('[role="tablist"]') === null), "Tab leaves the rail").toBe(true);
        await page.mouse.move(0, 0);
        await gear.blur();
        await shot(rail, theme, "gear-active");
        await noDots(settingsView(page));
        await axe(page, 'section[aria-label="Cluster settings"]');
      });

      test(`link a source, then unlink it ${theme}`, async ({ page }) => {
        await open(page, theme, "settings");
        const logCapture = card(page);
        await expect(settingsView(page).locator("header").getByText(/^cluster /)).toBeVisible();
        await expect(picker(page)).toHaveText("None");
        await expect(logCapture.getByRole("region", { name: /mapping$/ })).toHaveCount(0);
        await noDots(settingsView(page));
        await shot(settingsView(page), theme, "default");

        // The picker: each source's health sits on its name line, right after the name.
        await picker(page).click();
        const list = page.locator('[aria-label="Configured log sources"]');
        await expect(list).toBeVisible();
        const loki = list.getByRole("button", { name: /^qa-break-loki\b/ });
        const name = loki.locator("[data-source-name]");
        const health = name.locator("xpath=following-sibling::span[1]");
        await expect(health).toHaveText(/^(healthy|slow|failing|not checked yet)$/);
        const [nameBox, healthBox] = [(await name.boundingBox())!, (await health.boundingBox())!];
        expect(Math.abs((nameBox.y + nameBox.height / 2) - (healthBox.y + healthBox.height / 2)), "health on the name line").toBeLessThanOrEqual(2);
        expect(healthBox.x - (nameBox.x + nameBox.width), "health right after the name").toBeLessThanOrEqual(12);
        await noDots(list);
        // Names that share a prefix stay apart: every name shows in full (wrapped, never cut), carries a
        // title, and the picker has one column per source type present (Loki and Elasticsearch here).
        for (const source of ["qa-break-elasticsearch", "qa-break-elasticsearch-missing"]) {
          const label = list.getByRole("button", { name: new RegExp(`^${source}(\\s|$)`) }).locator("[data-source-name]");
          await expect(label).toHaveText(source);
          await expect(label).toHaveAttribute("title", source);
          const cut = await label.evaluate((el) => el.scrollWidth > el.clientWidth + 1 || getComputedStyle(el).textOverflow === "ellipsis");
          expect.soft(cut, `${source} is shown in full`).toBe(false);
        }
        const shown = await list.locator("[data-source-name]").evaluateAll((els) => els.map((el) => (el as HTMLElement).innerText.replace(/\s+/g, "")));
        expect.soft(new Set(shown).size, "no two sources show the same label").toBe(shown.length);
        const columns = await list.locator("section[aria-label$=' sources']").first().evaluate((el) => getComputedStyle(el.parentElement!).gridTemplateColumns.split(" ").length);
        expect.soft(columns, "one picker column per source type present").toBe(await list.locator("section[aria-label$=' sources']").count());
        await shot(page, theme, "picker-open");
        await page.keyboard.press("Escape");
        await expect(list).toHaveCount(0);
        await expect(picker(page)).toBeFocused();

        // Link Loki with "Use this source".
        await pick(page, "qa-break-loki");
        const mapping = logCapture.getByRole("region", { name: "Loki mapping" });
        await expect(mapping).toBeVisible();
        await expect(logCapture.getByRole("list", { name: "Where Versus reads logs" })).toContainText("Not saved");
        await mapping.getByRole("button", { name: "Use this source" }).click();
        await savedNote(page);
        await expect(mapping.getByText("Linked", { exact: true })).toBeVisible();
        expect((await stored(page)).break_logs.linked_source).toBe("qa-break-loki");
        await page.reload();
        await expect(picker(page)).toHaveText("qa-break-loki");
        await expect(card(page).getByRole("list", { name: "Where Versus reads logs" })).toContainText("Linked");
        // No unsaved-changes bar here: the card's Save is the only save.
        await expect(page.getByRole("region", { name: "Unsaved changes" })).toHaveCount(0);
        await mapping.getByRole("button", { name: "Test link" }).click();
        await expect(mapping.getByRole("button", { name: /^(Test link|Retry)$/ })).toBeEnabled({ timeout: 30_000 });
        await noDots(settingsView(page));
        // Space between the buttons and the card's bottom border, as drawn.
        const gap = await card(page).evaluate((el) => el.getBoundingClientRect().bottom - parseFloat(getComputedStyle(el).borderBottomWidth) - el.querySelector<HTMLElement>("button.btn-primary")!.getBoundingClientRect().bottom);
        expect.soft(gap, "space between Save and the card's bottom border").toBeGreaterThanOrEqual(25);
        await shot(card(page), theme, "linked");

        // Unlink: None, then the card's own Save.
        await pick(page, "None");
        await expect(card(page).getByRole("region", { name: /mapping$/ })).toHaveCount(0);
        const save = card(page).getByRole("button", { name: "Save", exact: true });
        await expect(save).toBeVisible();
        await shot(card(page), theme, "unlink-pending");
        await save.click();
        await savedNote(page);
        await expect(save).toHaveCount(0);
        expect((await stored(page)).break_logs.linked_source).toBe("");
        await page.reload();
        await expect(picker(page)).toHaveText("None");
      });

      test(`an invalid delay, then none ${theme}`, async ({ page }) => {
        await open(page, theme, "settings");
        await pick(page, "qa-break-loki");
        const mapping = card(page).getByRole("region", { name: "Loki mapping" });
        const delay = mapping.getByRole("spinbutton", { name: delayName });
        const save = mapping.getByRole("button", { name: /^(Use this source|Save)$/ });
        await expect(delay).toHaveValue("");
        await expect(delay).toHaveAttribute("placeholder", "Usual time for this source");
        for (const bad of ["-5", "4000", "1.5"]) {
          await delay.fill(bad);
          await expect(mapping.getByRole("alert")).toHaveText(delayError);
          await expect(delay).toHaveAttribute("aria-invalid", "true");
          await expect(save).toBeDisabled();
        }
        await noDots(card(page));
        await shot(card(page), theme, "delay-invalid");
        await delay.fill("30");
        await expect(mapping.getByRole("alert")).toHaveCount(0);
        await save.click();
        await savedNote(page);
        expect((await stored(page)).break_logs).toMatchObject({ linked_source: "qa-break-loki", ingest_delay: 30 });
        // Empty is "none": the source's own default.
        await page.reload();
        await expect(delay).toHaveValue("30");
        await delay.fill("");
        await expect(mapping.getByRole("alert")).toHaveCount(0);
        await mapping.getByRole("button", { name: "Save", exact: true }).click();
        await savedNote(page);
        expect((await stored(page)).break_logs).not.toHaveProperty("ingest_delay");
        await page.reload();
        await expect(delay).toHaveValue("");
        // Leave the source unlinked for the next theme.
        await pick(page, "None");
        await card(page).getByRole("button", { name: "Save", exact: true }).click();
        await savedNote(page);
      });
    }

    test("the Agent tab shows learning only", async ({ page }) => {
      for (const theme of themes) {
        await open(page, theme, "agent");
        const agent = page.getByRole("region", { name: "Kubernetes Agent", exact: true });
        await expect(agent.getByRole("region", { name: "Agent learning", exact: true })).toBeVisible();
        await expect(agent.getByRole("region", { name: "Log capture at break" })).toHaveCount(0);
        await expect(agent.getByRole("spinbutton", { name: delayName })).toHaveCount(0);
        await noDots(agent);
        await shot(page, theme, "agent-tab");
      }
    });

    test("two browser tabs with stale views never revert each other", async ({ browser }) => {
      const context = await browser.newContext({ viewport, deviceScaleFactor: 2 });
      const settingsPage = await context.newPage();
      await open(settingsPage, "dark", "settings");
      const agentPage = await context.newPage();
      await open(agentPage, "dark", "agent");
      const before = await stored(settingsPage);
      const learning = agentPage.getByRole("region", { name: "Agent learning", exact: true });
      const logs = learning.getByRole("switch", { name: "Logs learning" });
      await expect(logs).toBeEnabled();
      const bar = agentPage.getByRole("region", { name: "Unsaved changes" });

      // 1. The Agent tab saves learning; the settings tab still holds the old learning.
      await logs.click();
      await expect(bar).toContainText("1 unsaved change");
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      const afterLearning = await stored(agentPage);
      expect(afterLearning.learning.logs).toBe(!before.learning.logs);

      // 2. The stale settings tab saves log capture: learning stays as the Agent tab saved it.
      await pick(settingsPage, "qa-break-loki");
      const mapping = card(settingsPage).getByRole("region", { name: "Loki mapping" });
      await mapping.getByRole("spinbutton", { name: delayName }).fill("45");
      await mapping.getByRole("button", { name: "Use this source" }).click();
      await savedNote(settingsPage);
      const afterCapture = await stored(settingsPage);
      expect(afterCapture.learning).toEqual(afterLearning.learning);
      expect(afterCapture.break_logs).toMatchObject({ linked_source: "qa-break-loki", ingest_delay: 45 });

      // 3. The stale Agent tab saves learning again: log capture stays as the settings tab saved it.
      await logs.click();
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      const afterSecond = await stored(agentPage);
      expect(afterSecond.learning.logs).toBe(before.learning.logs);
      expect(afterSecond.break_logs).toMatchObject({ linked_source: "qa-break-loki", ingest_delay: 45 });

      // 4. And the stale settings tab once more.
      await mapping.getByRole("spinbutton", { name: delayName }).fill("60");
      await mapping.getByRole("button", { name: "Save", exact: true }).click();
      await expect(settingsPage.getByRole("status").filter({ hasText: "Log capture saved." })).toHaveCount(1);
      await expect.poll(async () => (await stored(settingsPage)).break_logs.ingest_delay).toBe(60);
      expect((await stored(settingsPage)).learning).toEqual(afterSecond.learning);
      await context.close();
    });

    test("leaves Loki linked for the missing-source phase", async ({ page }) => {
      await open(page, "dark", "settings");
      const settings = await stored(page);
      expect(settings.break_logs.linked_source).toBe("qa-break-loki");
      expect(settings.linked_source_missing).toBe(false);
    });
  });

  test.describe("after the linked source was removed from the server", () => {
    test.skip(phase !== "missing", "runs after the server restarts without the linked source");

    for (const theme of themes) {
      test(`save learning while the saved source is missing ${theme}`, async ({ page }) => {
        await open(page, theme, "agent");
        const before = await stored(page);
        expect(before.linked_source_missing).toBe(true);
        expect(before.break_logs.linked_source).toBe("qa-break-loki");
        const agent = page.getByRole("region", { name: "Kubernetes Agent", exact: true });
        const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
        const bar = agent.getByRole("region", { name: "Unsaved changes" });
        await learning.getByRole("switch", { name: "Logs learning" }).click();
        await bar.getByRole("button", { name: "Save changes" }).click();
        await expect(bar).toHaveCount(0);
        const after = await stored(page);
        expect(after.learning.logs).toBe(!before.learning.logs);
        expect(after.break_logs.linked_source).toBe("qa-break-loki");

        // The settings view names the missing source behind its one warning icon.
        await page.getByRole("tab", { name: "Cluster settings" }).click();
        const view = settingsView(page);
        const warnings = view.locator("header").getByText(/^Warnings/);
        await expect(warnings).toBeVisible();
        await warnings.hover();
        await expect(page.getByText("The saved source qa-break-loki is no longer available. It is not being read.")).toBeVisible();
        await noDots(view);
        await shot(page, theme, "source-missing");
        await page.mouse.move(0, 0);
      });
    }
  });
});
