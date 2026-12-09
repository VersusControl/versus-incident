// The AWS Issues page's Not assessed area folds a gap the server lists once
// for the account and once per Region (the IAM credential report is
// account-wide, yet each credential-report rule comes back for every Region)
// into one line per account and rule, and the Coverage page names the
// credential report once. Desktop and phone width, light and dark, at 2x.
//
// Deterministic intercepted UI evidence: run with E2E_UI_FIXTURES=1, which
// makes playwright.config.ts start the Vite dev server; every /api call is
// answered here. The answers are built in code in the shape of a real
// account's export (one account, 18 Regions). AWS_ISSUES_REPLAY_DIR, when
// set, points at a folder of exported API answers (issues-open.json,
// coverage.json, overview.json) to replay instead.
//
// Captures go to HARNESS_IMAGES_DIR through capturePath; what the page showed
// goes to $HARNESS_RESULTS_DIR/aws-not-assessed-fold.jsonl.
import {
  expect,
  test,
  type Browser,
  type BrowserContext,
  type Page,
  type Route,
} from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { capturePath, harnessResultsDir } from "./support/capture";

test.skip(
  process.env.E2E_UI_FIXTURES !== "1",
  "needs E2E_UI_FIXTURES=1 (the Vite dev server with intercepted answers)",
);
test.describe.configure({ mode: "serial" });

const VIEWPORTS = [
  { name: "1440", width: 1440, height: 900 },
  { name: "390", width: 390, height: 844 },
] as const;
type Viewport = (typeof VIEWPORTS)[number];
const THEMES = ["light", "dark"] as const;
type Theme = (typeof THEMES)[number];
const SECRET = "qa-not-assessed-secret";
const COOKIE = "versus_gateway_session=not-assessed-session";
const REPLAY = (process.env.AWS_ISSUES_REPLAY_DIR ?? "").trim();

const ACCOUNT = "111122223333";
const REGIONS = [
  "ap-northeast-1",
  "ap-northeast-2",
  "ap-northeast-3",
  "ap-south-1",
  "ap-southeast-1",
  "ap-southeast-2",
  "ap-southeast-5",
  "ca-central-1",
  "eu-central-1",
  "eu-north-1",
  "eu-west-1",
  "eu-west-2",
  "eu-west-3",
  "sa-east-1",
  "us-east-1",
  "us-east-2",
  "us-west-1",
  "us-west-2",
];
const CRED_FIX =
  "turn on optional data credential report (it needs iam:GenerateCredentialReport from the optional policy), or run aws iam generate-credential-report";

interface NotAssessedRow {
  rule: string;
  region?: string;
  missing: string[];
  add?: string[];
  fix?: string;
}
interface IssuesAnswer {
  not_assessed?: Array<{
    account: string;
    not_assessed: NotAssessedRow[] | null;
  }>;
  [k: string]: unknown;
}

/** One gap as the server lists it: once for the account, then once per Region. */
function perRegion(
  rule: string,
  input: string,
  add: string[],
  fix?: string,
  wide = true,
): NotAssessedRow[] {
  const rows: NotAssessedRow[] = wide
    ? [{ rule, missing: [input], add, ...(fix ? { fix } : {}) }]
    : [];
  for (const region of REGIONS)
    rows.push({
      rule,
      region,
      missing: [`${input} in ${region}`],
      add,
      ...(fix ? { fix } : {}),
    });
  return rows;
}

function builtIssues(): IssuesAnswer {
  const cred = ["iam:GenerateCredentialReport"];
  return {
    enabled: true,
    summary: {
      open: 0,
      critical: 0,
      high: 0,
      worth_a_look: 0,
      accounts_read: 1,
      accounts_total: 1,
      rejected_count: 0,
    },
    warning: { not_read: 2 },
    total: 0,
    rejected_count: 0,
    next_cursor: null,
    items: [],
    not_assessed: [
      {
        account: ACCOUNT,
        not_assessed: [
          ...perRegion(
            "access-key-old-in-use",
            "the IAM credential report",
            cred,
            CRED_FIX,
          ),
          ...perRegion(
            "console-user-without-mfa",
            "the IAM credential report",
            cred,
            CRED_FIX,
          ),
          ...perRegion(
            "root-access-key-or-use",
            "the IAM credential report",
            cred,
            CRED_FIX,
          ),
          {
            rule: "function-url-no-auth",
            missing: ["the function URL settings"],
            add: ["lambda:ListFunctionUrlConfigs"],
          },
          {
            rule: "function-url-no-auth",
            region: "ap-southeast-5",
            missing: ["the function URL settings in ap-southeast-5"],
            add: ["lambda:ListFunctionUrlConfigs"],
          },
          ...perRegion(
            "guardduty-finding",
            "the GuardDuty findings (off in AWS)",
            [],
            undefined,
            false,
          ),
        ],
      },
    ],
  };
}

function builtCoverage() {
  return {
    enabled: true,
    summary: {
      accounts_read: 1,
      accounts_total: 1,
      not_read: 2,
      capped: 0,
      off_in_aws: 1,
      resources_not_read: 0,
    },
    not_read: [
      {
        source: "credential-report",
        operation: "GenerateCredentialReport",
        outcome: "not_read",
        reason: "denied",
        accounts: [ACCOUNT],
        fix: ["iam:GenerateCredentialReport"],
        hides: `access key ages and use, console passwords, MFA and root use: no report has been generated; ${CRED_FIX}`,
      },
      {
        source: "lambda-urls",
        operation: "ListFunctionUrlConfigs",
        outcome: "not_read",
        reason: "denied",
        accounts: [ACCOUNT],
        total: 20,
        fix: ["lambda:ListFunctionUrlConfigs"],
        hides: "function URLs and how they authenticate",
      },
    ],
    capped: [],
    off_in_aws: [
      {
        source: "guardduty",
        outcome: "off_in_aws",
        reason: "not_enabled",
        accounts: [ACCOUNT],
        cant_run: "the GuardDuty finding check",
      },
    ],
    notes: [],
    not_gaps: { services_not_offered: 0, regions_not_enabled: 0, not_set: 0 },
    accounts: [{ account: ACCOUNT, read: "partial" }],
    regions: REGIONS,
  };
}

function replay(name: string): unknown | undefined {
  if (!REPLAY) return undefined;
  const file = path.join(REPLAY, name);
  return fs.existsSync(file)
    ? JSON.parse(fs.readFileSync(file, "utf8"))
    : undefined;
}

const ISSUES =
  (replay("issues-open.json") as IssuesAnswer | undefined) ?? builtIssues();
const COVERAGE = replay("coverage.json") ?? builtCoverage();
const OVERVIEW = replay("overview.json");

/** What the server sent, in the counts the page should fold it to. */
function serverShape(answer: IssuesAnswer) {
  const rows = (answer.not_assessed ?? []).flatMap((a) =>
    (a.not_assessed ?? []).map((r) => ({ account: a.account, ...r })),
  );
  const cred = rows.filter((r) =>
    (r.add ?? []).includes("iam:GenerateCredentialReport"),
  );
  const credRules = [...new Set(cred.map((r) => `${r.account}|${r.rule}`))];
  const lines = new Set(rows.map((r) => `${r.account}|${r.rule}`));
  return {
    entries: rows.length,
    credEntries: cred.length,
    credRules,
    credRegions: new Set(cred.map((r) => r.region).filter(Boolean)).size,
    lines: lines.size,
  };
}

async function json(route: Route, value: unknown, status = 200) {
  await route.fulfill({
    status,
    contentType: "application/json",
    body: JSON.stringify(value),
  });
}

async function installApi(page: Page, unmocked: Set<string>) {
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const p = url.pathname;
    if (p === "/api/auth/gateway-session" && request.method() === "POST") {
      if (request.headers()["x-gateway-secret"] !== SECRET)
        return json(route, { error: "unauthorized" }, 401);
      return route.fulfill({
        status: 204,
        headers: {
          "Set-Cookie": `${COOKIE}; Path=/; HttpOnly; SameSite=Strict`,
        },
        body: "",
      });
    }
    if (p === "/api/admin/config/agent") {
      if (!request.headers().cookie?.includes(COOKIE))
        return json(route, { error: "unauthorized" }, 401);
      return json(route, {});
    }
    if (p.endsWith("/deployment"))
      return json(route, { error: "community" }, 403);
    if (p === "/api/admin/aws/issues") {
      const state = url.searchParams.get("state") ?? "open";
      if (state !== "open")
        return json(route, {
          ...ISSUES,
          items: [],
          total: 0,
          next_cursor: null,
        });
      return json(route, ISSUES);
    }
    if (p === "/api/admin/aws/coverage") return json(route, COVERAGE);
    if (p === "/api/admin/aws/overview" && OVERVIEW)
      return json(route, OVERVIEW);
    if (p === "/api/admin/capabilities")
      return json(route, { search: false, report: false });
    if (p === "/api/admin/teams") return json(route, { teams: [] });
    if (p === "/api/admin/members") return json(route, { members: [] });
    unmocked.add(`${request.method()} ${p}`);
    return json(route, {});
  });
}

const contexts: BrowserContext[] = [];
test.afterEach(async () => {
  for (const c of contexts.splice(0)) await c.close().catch(() => {});
});

function record(name: string, data: Record<string, unknown>) {
  const file = path.join(harnessResultsDir(), "aws-not-assessed-fold.jsonl");
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.appendFileSync(
    file,
    JSON.stringify({ test: name, at: new Date().toISOString(), ...data }) +
      "\n",
  );
}

async function openSignedIn(
  browser: Browser,
  viewport: Viewport,
  theme: Theme,
  url: string,
) {
  const context = await browser.newContext({
    viewport: { width: viewport.width, height: viewport.height },
    deviceScaleFactor: 2,
    colorScheme: theme,
    locale: "en-US",
    timezoneId: "UTC",
  });
  contexts.push(context);
  await context.addInitScript(
    (t) => localStorage.setItem("versus.theme", t),
    theme,
  );
  const page = await context.newPage();
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  page.on("console", (m) => {
    if (m.type() === "error") errors.push(m.text());
  });
  const unmocked = new Set<string>();
  await installApi(page, unmocked);
  await page.goto(url);
  const secret = page.getByLabel("Gateway secret");
  const authed = page.getByTestId("app-authenticated");
  await expect(secret.or(authed).first()).toBeVisible();
  if (await secret.isVisible()) {
    await secret.fill(SECRET);
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
  }
  await expect(authed).toBeVisible();
  return { page, errors, unmocked };
}

/** Fonts loaded and `selector` holding the same box across two frames. */
async function steady(page: Page, selector: string) {
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  await expect
    .poll(
      () =>
        page.evaluate(
          (sel) =>
            new Promise<boolean>((resolve) => {
              const el = document.querySelector(sel);
              if (!el) return resolve(false);
              const a = el.getBoundingClientRect();
              requestAnimationFrame(() =>
                requestAnimationFrame(() => {
                  const b = el.getBoundingClientRect();
                  resolve(
                    a.x === b.x &&
                      a.y === b.y &&
                      a.width === b.width &&
                      a.height === b.height,
                  );
                }),
              );
            }),
          selector,
        ),
      { timeout: 10_000 },
    )
    .toBe(true);
}

/** The whole page: grow the viewport by what the main scroller hides, then shoot. */
async function shot(
  page: Page,
  viewport: Viewport,
  theme: Theme,
  surface: string,
  state: string,
) {
  const extra = await page.evaluate(() => {
    const m = document.querySelector("main");
    return m ? Math.max(0, m.scrollHeight - m.clientHeight) : 0;
  });
  if (extra > 0)
    await page.setViewportSize({
      width: viewport.width,
      height: viewport.height + extra,
    });
  await steady(page, "main");
  await page.screenshot({
    path: capturePath(surface, viewport.width, theme, state),
    animations: "disabled",
    fullPage: true,
  });
  if (extra > 0)
    await page.setViewportSize({
      width: viewport.width,
      height: viewport.height,
    });
}

async function horizontalOverflow(page: Page): Promise<boolean> {
  return page.evaluate(
    () =>
      document.documentElement.scrollWidth >
      document.documentElement.clientWidth + 1,
  );
}

const shape = serverShape(ISSUES);
const state = REPLAY ? "replay" : "fixture";

for (const viewport of VIEWPORTS) {
  for (const theme of THEMES) {
    test(`not assessed folds per-Region gaps ${viewport.name} ${theme}`, async ({
      browser,
    }) => {
      // The answer really carries the per-Region repeats this test is about.
      expect(shape.credRegions).toBeGreaterThan(1);
      const { page, errors, unmocked } = await openSignedIn(
        browser,
        viewport,
        theme,
        "/aws/issues",
      );
      const area = page.locator("[data-not-assessed]");
      await expect(area).toBeVisible();
      const summary = await page
        .locator("[data-not-assessed-summary]")
        .innerText();
      await page.locator("[data-not-assessed-toggle]").click();
      await expect(page.locator("[data-not-assessed-toggle]")).toHaveAttribute(
        "aria-expanded",
        "true",
      );
      const rows = await page
        .locator("[data-not-assessed-row]")
        .allInnerTexts();
      const credRows = rows.filter((r) => /credential report/i.test(r));
      const regionNamed = credRows.filter((r) =>
        REGIONS.some((g) => r.includes(g)),
      );
      const overflow = await horizontalOverflow(page);
      record(`issues ${viewport.name} ${theme}`, {
        state,
        shape,
        summary,
        rows,
        credRows: credRows.length,
        regionNamed,
        overflow,
        errors,
        unmocked: [...unmocked],
      });
      await area.scrollIntoViewIfNeeded();
      await steady(page, "[data-not-assessed]");
      await area.screenshot({
        path: capturePath(
          "aws-issues-not-assessed",
          viewport.width,
          theme,
          `${state}-expanded`,
        ),
        animations: "disabled",
      });
      await shot(page, viewport, theme, "aws-issues", `${state}-not-assessed`);

      // One line per account and credential-report rule, never one per Region.
      expect(credRows).toHaveLength(shape.credRules.length);
      expect(regionNamed).toEqual([]);
      expect(rows).toHaveLength(shape.lines);
      expect(summary).toContain(`${shape.lines} check`);
      expect(overflow).toBe(false);
    });

    test(`coverage names the credential report once ${viewport.name} ${theme}`, async ({
      browser,
    }) => {
      const { page, errors, unmocked } = await openSignedIn(
        browser,
        viewport,
        theme,
        "/aws/coverage",
      );
      const main = page.locator("main");
      await expect(main.getByText(/credential report/i).first()).toBeVisible();
      const text = await main.innerText();
      const mentions = REGIONS.filter((g) =>
        new RegExp(`credential report[^\\n]*${g}`, "i").test(text),
      );
      const overflow = await horizontalOverflow(page);
      record(`coverage ${viewport.name} ${theme}`, {
        state,
        credentialReportLines: text
          .split("\n")
          .filter((l) => /credential report/i.test(l)),
        mentions,
        overflow,
        errors,
        unmocked: [...unmocked],
      });
      await shot(
        page,
        viewport,
        theme,
        "aws-coverage",
        `${state}-not-assessed`,
      );
      expect(mentions).toEqual([]);
      expect(overflow).toBe(false);
    });
  }
}
