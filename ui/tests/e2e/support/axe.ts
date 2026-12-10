// Accessibility scan for browser e2e: injects axe-core into the page and
// returns the serious and critical violations.
//
// axe-core is not a dependency of the UI package. The scan reads the browser
// build from E2E_AXE_SCRIPT, or from the harness tools folder
// (`.state/_tools/axe/node_modules/axe-core/axe.min.js` under HARNESS_DIR,
// installed with `npm install --prefix <that folder> axe-core@4`). A spec calls
// axeScript() first and skips with AXE_MISSING when neither exists, so a run
// without axe reports the scan as skipped, never as passed.
import * as fs from "node:fs";
import * as path from "node:path";
import type { Page } from "@playwright/test";
import { harnessDir } from "./capture";

export const AXE_MISSING = "axe-core browser build not found (set E2E_AXE_SCRIPT or install it in the harness tools folder)";

export interface AxeFinding {
  id: string;
  impact: string;
  help: string;
  nodes: { target: string; summary: string }[];
}

/** Path to axe.min.js, or "" when it is not installed. */
export function axeScript(): string {
  const explicit = (process.env.E2E_AXE_SCRIPT ?? "").trim();
  if (explicit !== "") return fs.existsSync(explicit) ? path.resolve(explicit) : "";
  const dir = harnessDir();
  if (dir === "") return "";
  const candidate = path.join(dir, ".state", "_tools", "axe", "node_modules", "axe-core", "axe.min.js");
  return fs.existsSync(candidate) ? candidate : "";
}

/**
 * Runs axe (WCAG 2.0/2.1 A and AA rules) on the page, or inside `include` when
 * given, and returns the serious and critical violations.
 */
export async function seriousAxeFindings(page: Page, include?: string): Promise<AxeFinding[]> {
  const script = axeScript();
  if (script === "") throw new Error(AXE_MISSING);
  // Evaluated through the DevTools protocol: the app's CSP (script-src 'self')
  // refuses an injected <script> tag, and the scan must not need a weaker CSP.
  if (!(await page.evaluate(() => "axe" in window))) await page.evaluate(fs.readFileSync(script, "utf8"));
  const raw = await page.evaluate(async (scope) => {
    type AxeResult = {
      violations: {
        id: string;
        impact: string | null;
        help: string;
        nodes: { target: unknown[]; failureSummary?: string }[];
      }[];
    };
    const axe = (window as unknown as { axe: { run: (ctx: unknown, opts: unknown) => Promise<AxeResult> } }).axe;
    const result = await axe.run(scope ? { include: [[scope]] } : document, {
      runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] },
      resultTypes: ["violations"],
    });
    return result.violations.map((v) => ({
      id: v.id,
      impact: v.impact ?? "",
      help: v.help,
      nodes: v.nodes.slice(0, 8).map((n) => ({ target: n.target.map(String).join(" "), summary: (n.failureSummary ?? "").slice(0, 300) })),
    }));
  }, include ?? null);
  return raw.filter((v) => v.impact === "serious" || v.impact === "critical");
}
