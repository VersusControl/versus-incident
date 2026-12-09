import { expect, test, type Locator, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { env, openApp } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings } from "./support/axe";

// primary-blue-and-focus.spec.ts checks the primary button colour and the
// keyboard focus outline across pages that share them: Kubernetes
// "Investigate", fills on the Incidents page, and a confirm-dialog primary. The
// primary fill is blue-600 (#2563EB, hover #1D4ED8) in both themes, so white
// label text clears 4.5:1; the focus outline uses the link colour so it clears
// 3:1 on dark cards. It also runs an axe scan of the Kubernetes Overview in
// both themes. Run it with `harness.sh e2e ui primary-blue-and-focus` on a
// licensed Enterprise stack with a Kubernetes backend (fakekube populated).

const PRIMARY = "rgb(37, 99, 235)";
const PRIMARY_HOVER = "rgb(29, 78, 216)";
const OLD_PRIMARY = "rgb(59, 130, 246)";

function writeResult(name: string, data: unknown): void {
  const dir = path.join(harnessResultsDir(), "primary-blue-and-focus");
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, `${name}.json`), JSON.stringify(data, null, 2));
}

// styleOf reads the computed colours of an element and the first opaque
// background behind it, with the WCAG contrast of the text and the outline.
async function styleOf(el: Locator) {
  return el.evaluate((node) => {
    const parse = (c: string) => (c.match(/[\d.]+/g) ?? []).map(Number);
    const lum = (c: number[]) => {
      const [r, g, b] = c.slice(0, 3).map((v) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const ratio = (a: number[], b: number[]) => {
      const [x, y] = [lum(a), lum(b)].sort((m, n) => n - m);
      return Math.round(((x + 0.05) / (y + 0.05)) * 100) / 100;
    };
    let behind = node.parentElement;
    let behindBg = "rgb(0, 0, 0)";
    while (behind) {
      const bg = getComputedStyle(behind).backgroundColor;
      const p = parse(bg);
      if (p.length === 3 || (p.length === 4 && p[3] > 0.9)) {
        behindBg = bg;
        break;
      }
      behind = behind.parentElement;
    }
    const s = getComputedStyle(node);
    return {
      background: s.backgroundColor,
      color: s.color,
      outlineStyle: s.outlineStyle,
      outlineWidth: s.outlineWidth,
      outlineColor: s.outlineColor,
      behind: behindBg,
      textOnFill: ratio(parse(s.color), parse(s.backgroundColor)),
      outlineOnBehind: ratio(parse(s.outlineColor), parse(behindBg)),
      link: getComputedStyle(document.documentElement).getPropertyValue("--link").trim(),
    };
  });
}

async function keyboardFocus(page: Page, el: Locator): Promise<void> {
  // A key press first, so programmatic focus counts as keyboard focus.
  await page.keyboard.press("Shift");
  await el.focus();
  await expect(el).toBeFocused();
}

async function openKubernetes(page: Page, theme: "dark" | "light", view: "overview" | "issues") {
  await page.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
  await page.setViewportSize({ width: 1440, height: 1000 });
  await openApp(page, `/agent/kubernetes?view=${view}`);
  const panel = page.locator("#kubernetes-view-panel");
  await expect(panel).toBeVisible();
  await expect(panel.getByText(/^Loading/i)).toHaveCount(0, { timeout: 30_000 });
  return panel;
}

for (const theme of ["dark", "light"] as const) {
  test(`Kubernetes Investigate primary, hover, focus outline and Overview axe, ${theme}`, async ({ page }) => {
    test.skip(!env.licensed, "Kubernetes needs a licensed Enterprise scenario");
    const panel = await openKubernetes(page, theme, "overview");
    // Non-text marks keep blue-500 in dark (3:1 on a card) and blue-600 in light.
    await expect(panel.getByRole("heading", { name: /CPU capacity/ })).toBeVisible({ timeout: 20_000 });
    const marks = await page.evaluate(() => {
      const bar = document.querySelector('nav[aria-label="Primary"] [aria-current="page"] span[class*="w-0.5"]');
      const rails = [...document.querySelectorAll('#kubernetes-view-panel span[aria-hidden="true"]')]
        .filter((e) => e.className.includes("top-0") && e.className.includes("h-0.5") && getComputedStyle(e).backgroundImage.includes("gradient"))
        .map((e) => ({
          card: (e.parentElement?.querySelector("h2, h3")?.textContent ?? "").trim().slice(0, 30),
          start: getComputedStyle(e).backgroundImage.match(/rgba?\([^)]*\)/)?.[0] ?? "",
        }));
      return { bar: bar ? getComputedStyle(bar).backgroundColor : "no active bar", rails };
    });
    const railWant = theme === "dark" ? "rgba(59, 130, 246, 0.8)" : "rgba(37, 99, 235, 0.8)";
    // Every blue top rail, at any opacity: blue-500 or blue-600.
    const accentRails = marks.rails.filter((r) => /^rgba?\((59, 130, 246|37, 99, 235)\b/.test(r.start));
    const investigate = panel.getByRole("button", { name: /^Investigate / }).first();
    const present = await investigate.waitFor({ state: "visible", timeout: 20_000 }).then(() => true, () => false);
    test.skip(!present, "no broken workload to investigate; use the populated fakekube scenario");
    await expect(investigate).toBeVisible();
    const rest = await styleOf(investigate);
    await investigate.hover();
    await expect.poll(async () => (await styleOf(investigate)).background).toBe(PRIMARY_HOVER);
    const hover = await styleOf(investigate);
    await page.mouse.move(0, 0);
    await keyboardFocus(page, investigate);
    const focused = await styleOf(investigate);
    const box = (await investigate.boundingBox())!;
    await page.screenshot({
      path: capturePath("kubernetes-investigate", 1440, theme, "focus"),
      clip: { x: Math.max(0, box.x - 420), y: Math.max(0, box.y - 30), width: 560, height: box.height + 60 },
      animations: "disabled",
    });
    // A view tab and a secondary row button take the same outline.
    const tab = page.getByRole("tab", { name: /Workloads/ }).first();
    let tabFocus: unknown = "no tab";
    if (await tab.count()) {
      await keyboardFocus(page, tab);
      tabFocus = await styleOf(tab);
      const tb = (await tab.boundingBox())!;
      await page.screenshot({ path: capturePath("kubernetes-tab", 1440, theme, "focus"), clip: { x: Math.max(0, tb.x - 40), y: Math.max(0, tb.y - 20), width: 320, height: tb.height + 40 }, animations: "disabled" });
    }
    const timeline = panel.getByRole("button", { name: /^Timeline/ }).first();
    let timelineFocus: unknown = "no timeline button";
    if (await timeline.count()) {
      await keyboardFocus(page, timeline);
      timelineFocus = await styleOf(timeline);
    }
    await page.mouse.move(0, 0);
    await page.locator("main").evaluate((m) => m.scrollTo({ top: 0 }));
    await page.screenshot({ path: capturePath("kubernetes-overview", 1440, theme, "after"), animations: "disabled" });

    const scan = axeScript() !== "";
    const findings = scan ? await seriousAxeFindings(page) : AXE_MISSING;
    writeResult(`kubernetes-${theme}`, { rest, hover, focused, tabFocus, timelineFocus, marks, axe: findings });
    if (theme === "dark") expect(marks.bar, "sidebar active bar").toBe("rgb(59, 130, 246)");
    expect(accentRails.length, "blue card rails found").toBeGreaterThan(0);
    const railOk = (start: string) => (theme === "dark" ? start.startsWith("rgba(59, 130, 246") || start === "rgb(59, 130, 246)" : start.startsWith("rgba(37, 99, 235") || start === "rgb(37, 99, 235)");
    expect(accentRails.filter((r) => !railOk(r.start)), "card rails on the bright blue").toEqual([]);
    expect(marks.rails.some((r) => /CPU capacity/.test(r.card) && r.start === railWant), "the capacity card rail").toBe(true);

    expect(rest.background).toBe(PRIMARY);
    expect(rest.color).toBe("rgb(255, 255, 255)");
    expect(rest.textOnFill).toBeGreaterThanOrEqual(4.5);
    expect(hover.textOnFill).toBeGreaterThanOrEqual(4.5);
    expect(focused.outlineStyle).not.toBe("none");
    expect(parseFloat(focused.outlineWidth)).toBeGreaterThanOrEqual(2);
    expect(focused.outlineOnBehind).toBeGreaterThanOrEqual(3);
    test.skip(!scan, AXE_MISSING);
    expect(findings, "serious/critical axe findings on the Kubernetes Overview").toEqual([]);
  });
}

test("Incidents page and a confirm dialog use the new primary blue", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await openApp(page, "/incidents");
  await expect(page.getByTestId("app-authenticated")).toBeVisible();
  await page.waitForLoadState("domcontentloaded");
  await expect(page.locator("main")).toBeVisible();
  await expect(page.locator("main").getByText(/^Loading/)).toHaveCount(0, { timeout: 20_000 });
  const fills = await page.locator("main *").evaluateAll(
    (els, colours) =>
      els
        .filter((e) => {
          const r = e.getBoundingClientRect();
          return r.width > 0 && r.height > 0 && colours.includes(getComputedStyle(e).backgroundColor);
        })
        .map((e) => ({ tag: e.tagName.toLowerCase(), text: (e.textContent ?? "").trim().slice(0, 40), bg: getComputedStyle(e).backgroundColor, color: getComputedStyle(e).color })),
    [PRIMARY, OLD_PRIMARY],
  );
  await page.screenshot({ path: capturePath("incidents", 1440, "dark", "primaries"), animations: "disabled" });
  const dialog: Record<string, unknown> = {};
  // A modal primary: Logs → select a row → Assign to service.
  await page.goto("/agent/logs");
  const select = page.getByRole("checkbox", { name: /^Select pattern / }).first();
  if (await select.waitFor({ state: "visible", timeout: 20_000 }).then(() => true, () => false)) {
    await select.check();
    await page.getByRole("button", { name: /Assign to service/ }).first().click();
    const modal = page.getByRole("dialog");
    await expect(modal).toBeVisible();
    const primary = modal.locator(".btn-primary").first();
    await expect(primary).toBeVisible();
    dialog.primary = await styleOf(primary);
    await page.screenshot({ path: capturePath("logs-assign-dialog", 1440, "dark", "primary"), animations: "disabled" });
    await modal.getByRole("button", { name: "Cancel" }).click();
    await expect(modal).toHaveCount(0);
  } else {
    dialog.primary = "no learned log rows to select";
  }
  writeResult("incidents-and-dialog", { fills, dialog });
  expect(fills.filter((f) => f.bg === OLD_PRIMARY && f.color === "rgb(255, 255, 255)"), "white text on the old primary blue").toEqual([]);
  if (typeof dialog.primary === "object") expect((dialog.primary as { background: string }).background).toBe(PRIMARY);
});
