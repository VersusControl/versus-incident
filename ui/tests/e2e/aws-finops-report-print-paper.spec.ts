// The FinOps monthly report prints on white paper whatever the app theme:
// in print the root turns light and white, so the page margins (painted in
// the canvas colour, which follows the root's color-scheme) are white too.
// Each test saves the PDF in the run's results for a pixel check of its
// margins.
//
// The stack is the harness's aws-changes.sh browser-up on fakeaws with Cost
// Explorer on (the FinOps stack of aws-docs-capture.sh). Nothing reaches AWS.
//
// Env: E2E_AWS_FINOPS_REPORT=1 (required).
import { expect, test } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { openApp } from "./helpers";
import { harnessResultsDir } from "./support/capture";

test.skip(process.env.E2E_AWS_FINOPS_REPORT !== "1", "needs the FinOps fakeaws browser stack");

for (const theme of ["dark", "light"] as const) {
  test(`report prints on white paper from the ${theme} app theme`, async ({ browser }) => {
    test.setTimeout(600_000);
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: theme });
    await context.addInitScript((t) => localStorage.setItem("versus.theme", t), theme);
    const page = await context.newPage();
    try {
      await openApp(page, "/aws/finops");
      await page.goto("/aws/finops/report");
      await expect(page.locator('.finops-report section[data-page="1"]')).toBeVisible({ timeout: 120_000 });
      await page.emulateMedia({ media: "print" });
      const root = await page.evaluate(() => {
        const read = (el: Element) => {
          const s = getComputedStyle(el);
          return { scheme: s.colorScheme, background: s.backgroundColor };
        };
        return { theme: document.documentElement.dataset.theme ?? "", html: read(document.documentElement), body: read(document.body) };
      });
      // Row markers sit on their label's line, and the three cards print alike, with no shadow.
      const paper = await page.evaluate(() => {
        const report = document.querySelector(".finops-report")!;
        const firstLine = (el: Element) => {
          const range = document.createRange();
          range.selectNodeContents(el);
          return range.getClientRects()[0] ?? el.getBoundingClientRect();
        };
        const markers = Array.from(report.querySelectorAll<HTMLElement>("[data-marker]")).map((m) => {
          const label = m.closest("tr, li[data-entry]")!.querySelector("[data-label]")!;
          const mr = m.getBoundingClientRect();
          const lr = firstLine(label);
          return { n: m.textContent ?? "", off: Math.round((mr.top + mr.height / 2 - (lr.top + lr.height / 2)) * 10) / 10 };
        });
        const cards = Array.from(report.querySelectorAll<HTMLElement>('section[data-page="1"] .card')).map((c) => {
          const s = getComputedStyle(c);
          return { shadow: s.boxShadow, background: s.backgroundColor, border: s.borderColor };
        });
        return { markers, cards };
      });
      const pdf = path.join(harnessResultsDir(), `aws-finops-report-paper-${theme}.pdf`);
      fs.mkdirSync(path.dirname(pdf), { recursive: true });
      await page.pdf({ path: pdf, format: "A4", printBackground: true });
      fs.appendFileSync(path.join(harnessResultsDir(), "aws-finops-report-print-paper.jsonl"), JSON.stringify({ theme, root, pdf, paper }) + "\n");
      expect(root.html.scheme).toBe("light");
      expect(root.html.background).toBe("rgb(255, 255, 255)");
      expect(root.body.background).toBe("rgb(255, 255, 255)");
      expect(paper.markers.length, "row markers").toBeGreaterThan(0);
      expect(paper.markers.filter((m) => Math.abs(m.off) > 2), "markers off their label's centre").toEqual([]);
      expect(paper.cards.length, "summary cards").toBe(3);
      expect(paper.cards.map((c) => c.shadow), "card shadows in print").toEqual(["none", "none", "none"]);
      expect(new Set(paper.cards.map((c) => JSON.stringify(c))).size, "the three cards print alike").toBe(1);
    } finally {
      await context.close();
    }
  });
}
