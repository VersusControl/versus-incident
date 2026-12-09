import { expect, test } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { capturePath, harnessResultsDir } from "./support/capture";
import { openApp } from "./helpers";

// The shell's own pages render at once for a session with no SSO (an OSS
// gateway-secret operator) and stay rendered: the shell never waits on a
// role it will not get, and a page that reads the role itself never sends
// the shell back to loading. Each page records how long it took and what
// the deployment and session probes answered.

// The Kubernetes page lives at /agent/kubernetes; /kubernetes is not a route and lands on Now.
const PAGES = ["/now", "/incidents", "/agent/kubernetes", "/settings", "/aws/overview"];
const THEMES = ["dark", "light"] as const;
const VIEWPORTS = [
  { name: "desktop", width: 1440, height: 900 },
  { name: "mobile", width: 390, height: 844 },
] as const;

function record(data: Record<string, unknown>) {
  const dir = harnessResultsDir();
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  fs.appendFileSync(path.join(dir, "shell-pages-render.jsonl"), `${JSON.stringify({ at: new Date().toISOString(), ...data })}\n`);
}

for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`shell pages render without waiting on a role (${viewport.name}, ${theme})`, async ({ browser }) => {
      const context = await browser.newContext({ viewport: { width: viewport.width, height: viewport.height }, colorScheme: theme });
      await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
      const page = await context.newPage();
      const probes: string[] = [];
      page.on("response", (r) => {
        const u = new URL(r.url());
        if (u.pathname.startsWith("/enterprise/api/sso/")) probes.push(`${r.status()} ${u.pathname}`);
      });
      await openApp(page, "/now");
      try {
        for (const p of PAGES) {
          probes.length = 0;
          const started = Date.now();
          await page.goto(p);
          await expect(page.getByTestId("app-authenticated")).toBeVisible({ timeout: 30_000 });
          // The shell leaves its pending state and the page draws its own heading.
          await expect(page.locator("[data-shell-pending]")).toHaveCount(0, { timeout: 15_000 });
          await expect(page.locator("#main h1").first()).toBeVisible({ timeout: 15_000 });
          // The page asked for is the page drawn, not a redirect to the landing page.
          expect(new URL(page.url()).pathname, `${p}: landed elsewhere`).toBe(p);
          const ms = Date.now() - started;
          // And stays: a part of the page reading the role does not unmount it again.
          await page.waitForLoadState("networkidle").catch(() => {});
          const pendingAfter = await page.locator("[data-shell-pending]").count();
          // The Agent tile settles to a value, "off" included, never a skeleton that stays.
          if (p === "/now") await expect(page.locator('a[href="/agent"] .sk')).toHaveCount(0, { timeout: 15_000 });
          // An empty incident list shows its words whole inside the screen.
          const empty = page.getByTestId("incidents-empty");
          if (p === "/incidents" && (await empty.count()) > 0) {
            const fit = await empty.evaluate((el) => {
              const r = el.getBoundingClientRect();
              const clipped = [...el.querySelectorAll("div")].some((d) => d.scrollWidth > d.clientWidth + 1);
              return { left: r.left, right: r.right, width: window.innerWidth, clipped };
            });
            expect(fit.left, "/incidents: empty state starts on screen").toBeGreaterThanOrEqual(0);
            expect(fit.right, "/incidents: empty state ends on screen").toBeLessThanOrEqual(fit.width);
            expect(fit.clipped, "/incidents: empty state words cut").toBe(false);
          }
          await page.screenshot({ path: capturePath(`shell-${p.replace(/\//g, "-").replace(/^-/, "")}`, viewport.width, theme, "no-sso"), animations: "disabled" });
          record({ page: p, viewport: viewport.name, theme, ms, pendingAfter, probes: [...probes] });
          expect(pendingAfter, `${p}: the shell went back to pending`).toBe(0);
          expect(ms, `${p} rendered in ${ms} ms`).toBeLessThan(5_000);
        }
      } finally {
        await context.close();
      }
    });
  }
}
