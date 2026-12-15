import { expect, test, type Browser, type BrowserContext, type Page } from "@playwright/test";
import * as fs from "node:fs";
import * as path from "node:path";
import { execFileSync } from "node:child_process";
import * as https from "node:https";
import { openApp, signInWithGatewaySecret } from "./helpers";
import { capturePath, harnessResultsDir } from "./support/capture";

// Kubernetes Topology map against live stacks; nothing is intercepted unless
// a test says so (its captures are then labelled as fixture-modified).
//
//   E2E_TOPOLOGY_SCALE_CLUSTERS   comma list of large clusters on E2E_BASE_URL (timings, cap, stability, bundle)
//   E2E_TOPOLOGY_RICH_BASE_URL    an app reading a real cluster with links (levels, lines, drawer, keyboard)
//   E2E_TOPOLOGY_RICH_CLUSTER     its cluster id
//   E2E_TOPOLOGY_RICH_NAMESPACE   a namespace with an app, a Service and an Ingress (default shop)
//   E2E_TOPOLOGY_RICH_FOCUS       a resource ref there, Kind/ns/name (default Deployment/shop/qa-web)
//   E2E_TOPOLOGY_RICH_GROUP       the app card that holds the focus resource, when it is not named after it
//   E2E_TOPOLOGY_KUBECONFIG, E2E_TOPOLOGY_KUBE_CONTEXT  kubectl access to the rich cluster (deleted-focus case)
//   E2E_TOPOLOGY_CROWDED_NAMESPACE  a namespace of the rich cluster with more than 300 apps
//   E2E_AXE_SCRIPT                path to axe.min.js
//   E2E_TOPOLOGY_SHAPES_CLUSTER   a cluster on E2E_TOPOLOGY_RICH_BASE_URL (or E2E_BASE_URL) seeded with
//                                 fakekube's workload shapes (fakekube -shapes)

const scaleClusters = (process.env.E2E_TOPOLOGY_SCALE_CLUSTERS ?? "").split(",").map((s) => s.trim()).filter(Boolean);
const richBase = (process.env.E2E_TOPOLOGY_RICH_BASE_URL ?? "").trim();
const richCluster = (process.env.E2E_TOPOLOGY_RICH_CLUSTER ?? "").trim();
const richNamespace = (process.env.E2E_TOPOLOGY_RICH_NAMESPACE ?? "shop").trim();
const richFocus = (process.env.E2E_TOPOLOGY_RICH_FOCUS ?? `Deployment/${richNamespace}/qa-web`).trim();
const axePath = (process.env.E2E_AXE_SCRIPT ?? "").trim();
const surface = "kubernetes-topology";
const viewports = [{ width: 1440, height: 900 }, { width: 390, height: 844 }];
const themes = ["light", "dark"] as const;

function writeResult(name: string, value: unknown) {
  const dir = harnessResultsDir();
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, name), JSON.stringify(value, null, 2));
}

function percentile(values: number[], p: number): number {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted.length ? sorted[Math.min(sorted.length - 1, Math.ceil((p / 100) * sorted.length) - 1)] : NaN;
}

async function themed(context: BrowserContext, theme: "light" | "dark") {
  await context.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
}

async function richContext(browser: Browser, viewport: { width: number; height: number }, theme: "light" | "dark") {
  const context = await browser.newContext({ baseURL: richBase, viewport, deviceScaleFactor: 2, colorScheme: theme });
  await themed(context, theme);
  const page = await context.newPage();
  await page.goto("/agent/kubernetes");
  await signInWithGatewaySecret(page);
  return { context, page };
}

const topologyUrl = (cluster: string, params: Record<string, string> = {}) => `/agent/kubernetes?${new URLSearchParams({ cluster, view: "topology", ...params })}`;
const topology = (page: Page) => page.getByRole("region", { name: "Kubernetes topology", exact: true });
const levelOf = (page: Page) => topology(page).getAttribute("data-topology-level");

/** Geometry problems of the drawn map: overlapping cards, clipped card text, page wider than the screen. */
async function mapGeometry(page: Page) {
  return page.evaluate(() => {
    const cards = Array.from(document.querySelectorAll<HTMLElement>(".react-flow__node")).map((el) => ({ id: el.getAttribute("data-id") ?? "", r: el.getBoundingClientRect() }));
    const overlaps: string[] = [];
    for (let i = 0; i < cards.length; i++) for (let j = i + 1; j < cards.length; j++) {
      const a = cards[i].r, b = cards[j].r;
      const w = Math.min(a.right, b.right) - Math.max(a.left, b.left), h = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
      if (w > 1 && h > 1) overlaps.push(`${cards[i].id} x ${cards[j].id}`);
    }
    // Card text that is cut without an ellipsis (a truncate shows the full words in its title).
    const clipped = Array.from(document.querySelectorAll<HTMLElement>("[data-card] *")).filter((el) => el.children.length === 0 && el.scrollWidth > el.clientWidth + 1 && getComputedStyle(el).textOverflow !== "ellipsis" && getComputedStyle(el).overflow !== "visible").map((el) => el.textContent?.trim() ?? "");
    return { cards: cards.length, overlaps, clipped, pageOverflow: document.documentElement.scrollWidth > window.innerWidth + 1 };
  });
}

async function axe(page: Page, scope: string) {
  if (!axePath) return null;
  if (!(await page.evaluate(() => "axe" in window))) await page.evaluate(fs.readFileSync(axePath, "utf8"));
  return page.evaluate(async (selector) => {
    const run = (window as unknown as { axe: { run: (ctx: unknown, opts: unknown) => Promise<{ violations: Array<{ id: string; impact: string; nodes: Array<{ target: string[]; failureSummary?: string }> }> }> } }).axe.run;
    const out = await run({ include: [[selector]] }, { resultTypes: ["violations"] });
    return out.violations.map((v) => ({ id: v.id, impact: v.impact, nodes: v.nodes.slice(0, 5).map((n) => ({ target: n.target.join(" "), summary: n.failureSummary })) }));
  }, scope);
}

async function shot(page: Page, width: number, theme: string, state: string) {
  await page.screenshot({ path: capturePath(surface, width, theme, state), fullPage: true, animations: "disabled" });
}

async function waitDrawn(page: Page) {
  await expect(page.locator("[data-card]").first()).toBeVisible({ timeout: 20_000 });
  await expect(topology(page).locator('[aria-busy="true"]')).toHaveCount(0);
}

// ------------------------------------------------------------------ levels on a cluster with links
test.describe("Kubernetes topology levels", () => {
  test.skip(!richBase || !richCluster, "E2E_TOPOLOGY_RICH_BASE_URL and E2E_TOPOLOGY_RICH_CLUSTER not set");
  for (const viewport of viewports) for (const theme of themes) {
    test(`namespaces, groups and focus with search and drawer ${viewport.width} ${theme}`, async ({ browser }) => {
      test.setTimeout(240_000);
      const { context, page } = await richContext(browser, viewport, theme);
      const phone = viewport.width < 640;
      const report: Record<string, unknown> = {};
      try {
        await page.goto(topologyUrl(richCluster));
        await expect(topology(page)).toBeVisible();
        if (phone) {
          // Phones open in the List view.
          await expect(topology(page).locator("[data-list]")).toBeVisible({ timeout: 20_000 });
          await expect(page.getByRole("group", { name: "View" }).getByRole("button", { name: "List" })).toHaveAttribute("aria-pressed", "true");
          await shot(page, viewport.width, theme, "namespaces-list");
          await page.getByRole("group", { name: "View" }).getByRole("button", { name: "Map" }).click();
        }
        await waitDrawn(page);
        report.namespaces = { geometry: await mapGeometry(page), axe: await axe(page, 'section[aria-label="Kubernetes topology"]') };
        await shot(page, viewport.width, theme, "namespaces-map");

        await page.locator(`[data-card="ns:${richNamespace}"]`).click();
        await expect.poll(() => levelOf(page)).toBe("groups");
        await waitDrawn(page);
        expect(new URL(page.url()).searchParams.get("namespace")).toBe(richNamespace);
        report.groups = { geometry: await mapGeometry(page), axe: await axe(page, 'section[aria-label="Kubernetes topology"]'), legend: await page.locator("[data-legend] [data-key]").allTextContents() };
        await shot(page, viewport.width, theme, "groups-map");

        const [, , name] = richFocus.split("/");
        // E2E_TOPOLOGY_RICH_GROUP names the app card when it differs from the resource (an app.kubernetes.io/part-of group).
        const groupCard = page.locator('[data-card^="app:"]').filter({ hasText: (process.env.E2E_TOPOLOGY_RICH_GROUP ?? "").trim() || name }).first();
        await groupCard.click();
        await expect.poll(() => new URL(page.url()).searchParams.get("group")).toBeTruthy();
        await waitDrawn(page);
        report.app = { geometry: await mapGeometry(page), axe: await axe(page, 'section[aria-label="Kubernetes topology"]') };
        await shot(page, viewport.width, theme, "app-map");

        await page.locator(`[data-card="res:${richFocus}"]`).click();
        await expect.poll(() => levelOf(page)).toBe("focus");
        await waitDrawn(page);
        // The focus map draws direct links and the chain of what the resource owns; there is no hops switch.
        await expect(page.getByRole("group", { name: "Hops" })).toHaveCount(0);
        const cardsSeen = await page.locator("[data-card]").count();
        await shot(page, viewport.width, theme, "focus-map");
        if (process.env.E2E_TOPOLOGY_DOCS === "1" && !phone) {
          // Documentation views on the focus map.
          const found = page.getByRole("listbox", { name: "Resources found" }).getByRole("option");
          await page.getByRole("combobox", { name: "Find a resource" }).fill(name.slice(0, 5));
          await expect(found.filter({ hasText: name }).first()).toBeVisible({ timeout: 15_000 });
          await expect(found.filter({ hasText: /^\W*$/ })).toHaveCount(0);
          await shot(page, viewport.width, theme, "docs-search");
          await page.getByRole("combobox", { name: "Find a resource" }).fill("");
          await page.keyboard.press("Escape");
          await expect(found).toHaveCount(0);
          await page.locator(`[data-card="res:${richFocus}"]`).click();
          await expect(page.locator("[data-drawer-panel]")).toBeVisible();
          await page.waitForTimeout(400); // testlint:allow the reveal pans with a short animation
          await shot(page, viewport.width, theme, "docs-drawer");
          await page.keyboard.press("Escape");
          await expect(page.locator("[data-drawer-panel]")).toHaveCount(0);
        }
        report.focus = { cardsSeen, geometry: await mapGeometry(page), axe: await axe(page, 'section[aria-label="Kubernetes topology"]'), legend: await page.locator("[data-legend] [data-key]").allTextContents() };

        // The details drawer: a right-hand panel on a wide screen, a bottom sheet on a phone.
        const viewportBefore = await page.locator(".react-flow__viewport").evaluate((el) => (el as HTMLElement).style.transform);
        const resourceCards = page.locator('[data-card^="res:"]');
        const other = resourceCards.nth((await resourceCards.count()) > 1 ? 1 : 0);
        await other.click();
        const panel = page.locator("[data-drawer-panel]");
        await expect(panel).toBeVisible();
        await expect(page.getByRole("button", { name: "Close details" })).toBeFocused();
        const drawer = await panel.boundingBox();
        const pane = await page.locator("[data-map-pane]").boundingBox();
        // With the drawer open, every card is whole inside the pane and clear of the drawer; no two line labels overlap.
        await page.waitForTimeout(400); // testlint:allow the reveal pans with a short animation
        const drawerView = await page.evaluate(() => {
          const pane = document.querySelector("[data-map-pane]")!.getBoundingClientRect();
          const panel = document.querySelector("[data-drawer-panel]")!.getBoundingClientRect();
          const phoneSheet = panel.width > pane.width - 24;
          const cards = Array.from(document.querySelectorAll<HTMLElement>(".react-flow__node")).map((el) => ({ id: el.getAttribute("data-id"), r: el.getBoundingClientRect() }));
          const cut = phoneSheet ? [] : cards.filter(({ r }) => r.left < pane.left - 1 || r.right > pane.right + 1 || r.top < pane.top - 1 || r.bottom > pane.bottom + 1).map((c) => c.id);
          const underDrawer = phoneSheet ? [] : cards.filter(({ r }) => r.right > panel.left + 1 && r.left < panel.right && r.bottom > panel.top && r.top < panel.bottom).map((c) => c.id);
          const labels = Array.from(document.querySelectorAll<HTMLElement>("[data-edge-label], [data-count-badge]")).map((el) => ({ id: el.getAttribute("data-edge-label") ?? "badge", r: el.getBoundingClientRect() })).filter(({ r }) => r.width > 0);
          const labelOverlaps: string[] = [];
          for (let i = 0; i < labels.length; i++) for (let j = i + 1; j < labels.length; j++) {
            const a = labels[i].r, b = labels[j].r;
            if (Math.min(a.right, b.right) - Math.max(a.left, b.left) > 1 && Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top) > 1) labelOverlaps.push(`${labels[i].id} x ${labels[j].id}`);
          }
          return { cut, underDrawer, labelOverlaps, phoneSheet };
        });
        report.drawer = { drawer, pane, drawerView, axe: await axe(page, "[data-drawer-panel]") };
        if (phone) {
          expect(drawer!.width).toBeGreaterThan(pane!.width - 24);
          // The sheet sits over the lower part of the map card (pane and line key), below the chosen card.
          const card = await topology(page).locator("[data-level]").boundingBox();
          expect(Math.abs(drawer!.y + drawer!.height - (card!.y + card!.height))).toBeLessThan(12);
          expect(drawer!.y).toBeGreaterThan(pane!.y + pane!.height / 3);
        } else {
          expect(drawer!.x).toBeGreaterThan(pane!.x + pane!.width / 2);
        }
        await shot(page, viewport.width, theme, "focus-drawer");
        await page.keyboard.press("Escape");
        await expect(panel).toHaveCount(0);
        await page.waitForTimeout(400); // testlint:allow the view returns with a short animation
        const viewportAfter = await page.locator(".react-flow__viewport").evaluate((el) => (el as HTMLElement).style.transform);
        report.drawerRestore = { viewportBefore, viewportAfter };
        await shot(page, viewport.width, theme, "focus-after-drawer");

        // Search opens a resource's focus.
        const search = page.getByRole("combobox", { name: "Find a resource" });
        await search.fill(name.slice(0, 5));
        await expect(page.getByRole("listbox", { name: "Resources found" }).getByRole("option").first()).toBeVisible({ timeout: 15_000 });
        await shot(page, viewport.width, theme, "search-open");
        report.search = { options: await page.getByRole("listbox", { name: "Resources found" }).getByRole("option").allTextContents(), axe: await axe(page, 'section[aria-label="Kubernetes topology"]') };
        await page.getByRole("listbox", { name: "Resources found" }).getByRole("option").first().click();
        await expect.poll(() => levelOf(page)).toBe("focus");
      } finally {
        writeResult(`levels-${viewport.width}-${theme}.json`, report);
        await context.close();
      }
      const problems = Object.entries(report).flatMap(([level, r]) => {
        const g = (r as { geometry?: { overlaps: string[]; clipped: string[]; pageOverflow: boolean } }).geometry;
        const a = (r as { axe?: Array<{ id: string; impact: string }> | null }).axe ?? [];
        return [
          ...(g?.overlaps ?? []).map((o) => `${level}: cards overlap ${o}`),
          ...(g?.clipped ?? []).map((t) => `${level}: text clipped "${t}"`),
          ...(g?.pageOverflow ? [`${level}: page wider than the screen`] : []),
          ...(((r as { drawerView?: { cut: string[]; underDrawer: string[]; labelOverlaps: string[] } }).drawerView?.cut ?? []).map((id) => `${level}: card cut by the pane ${id}`)),
          ...(((r as { drawerView?: { cut: string[]; underDrawer: string[]; labelOverlaps: string[] } }).drawerView?.underDrawer ?? []).map((id) => `${level}: card under the drawer ${id}`)),
          ...(((r as { drawerView?: { cut: string[]; underDrawer: string[]; labelOverlaps: string[] } }).drawerView?.labelOverlaps ?? []).map((id) => `${level}: labels overlap ${id}`)),
          ...(level === "drawerRestore" && (r as { viewportBefore: string; viewportAfter: string }).viewportBefore !== (r as { viewportBefore: string; viewportAfter: string }).viewportAfter ? [`closing the drawer left the view at ${(r as { viewportAfter: string }).viewportAfter}, not ${(r as { viewportBefore: string }).viewportBefore}`] : []),
          ...a.filter((v) => ["serious", "critical"].includes(v.impact)).map((v) => `${level}: axe ${v.id} (${v.impact})`),
        ];
      });
      expect(problems).toEqual([]);
    });
  }
});

// ------------------------------------------------------------------ keyboard only
test.describe("Kubernetes topology by keyboard", () => {
  test.skip(!richBase || !richCluster, "E2E_TOPOLOGY_RICH_BASE_URL and E2E_TOPOLOGY_RICH_CLUSTER not set");
  test.use({ viewport: { width: 1440, height: 900 } });
  test("every level is reachable and focus reveals the card", async ({ browser }) => {
    test.setTimeout(180_000);
    const { context, page } = await richContext(browser, { width: 1440, height: 900 }, "dark");
    const trail: string[] = [];
    try {
      await page.goto(topologyUrl(richCluster));
      await waitDrawn(page);
      const tabTo = async (selector: string, limit = 60) => {
        for (let i = 0; i < limit; i++) {
          await page.keyboard.press("Tab");
          const hit = await page.evaluate((s) => document.activeElement?.matches(s) ?? false, selector);
          if (hit) {
            // A focused card is inside the visible map pane.
            const inside = await page.evaluate(() => {
              const el = document.activeElement as HTMLElement, pane = document.querySelector("[data-map-pane]")!.getBoundingClientRect(), r = el.getBoundingClientRect();
              return r.left >= pane.left - 1 && r.right <= pane.right + 1 && r.top >= pane.top - 1 && r.bottom <= pane.bottom + 1;
            });
            trail.push(`${await page.evaluate(() => document.activeElement?.getAttribute("aria-label") ?? "")} inside=${inside}`);
            expect(inside, "the focused card is revealed in the map").toBe(true);
            return;
          }
        }
        throw new Error(`no ${selector} reached by Tab`);
      };
      await page.getByRole("combobox", { name: "Find a resource" }).focus();
      await tabTo(`[data-card="ns:${richNamespace}"]`);
      await page.keyboard.press("Enter");
      await expect.poll(() => levelOf(page)).toBe("groups");
      await waitDrawn(page);
      await page.getByRole("combobox", { name: "Find a resource" }).focus();
      await tabTo('[data-card^="res:"]');
      await page.keyboard.press("Enter");
      await expect.poll(() => levelOf(page)).toBe("focus");
      await waitDrawn(page);
      await page.getByRole("combobox", { name: "Find a resource" }).focus();
      // Every card in the focus map, one by one. The first one comes after the
      // Filters panel's toggles, so it may take as many Tabs as the first level.
      const total = await page.locator('[data-card^="res:"]').count();
      for (let i = 0; i < total; i++) await tabTo('[data-card^="res:"]', 60);
      await page.keyboard.press("Enter");
      await expect(page.locator("[data-drawer-panel]")).toBeVisible();
      await expect(page.getByRole("button", { name: "Close details" })).toBeFocused();
      const opener = trail.at(-1);
      await page.keyboard.press("Escape");
      await expect(page.locator("[data-drawer-panel]")).toHaveCount(0);
      expect(await page.evaluate(() => document.activeElement?.getAttribute("data-card") ?? ""), `focus returns to the card (${opener})`).toMatch(/^res:/);
    } finally {
      writeResult("keyboard.json", { trail });
      await context.close();
    }
  });
});

// ------------------------------------------------------------------ URL deep links and history
test.describe("Kubernetes topology addresses", () => {
  test.skip(!richBase || !richCluster, "E2E_TOPOLOGY_RICH_BASE_URL and E2E_TOPOLOGY_RICH_CLUSTER not set");
  test("deep links open each level; back and forward step through levels", async ({ browser }) => {
    test.setTimeout(180_000);
    const { context, page } = await richContext(browser, { width: 1440, height: 900 }, "dark");
    const history: Array<{ step: string; url: string; level: string | null }> = [];
    const note = async (step: string) => history.push({ step, url: new URL(page.url()).search, level: await topology(page).getAttribute("data-topology-level", { timeout: 3000 }).catch(() => "<no topology on screen>") });
    try {
      for (const [params, level] of [[{ level: "groups", namespace: richNamespace }, "groups"], [{ level: "focus", ref: richFocus }, "focus"], [{}, "namespaces"]] as const) {
        await page.goto(topologyUrl(richCluster, params));
        await waitDrawn(page);
        expect(await levelOf(page)).toBe(level);
        if (level === "focus") await expect(page.getByRole("group", { name: "Hops" })).toHaveCount(0);
      }
      await page.goto(`/agent/kubernetes?cluster=${encodeURIComponent(richCluster)}`);
      await page.getByRole("tab", { name: "Topology" }).click();
      await waitDrawn(page);
      await note("tab");
      await page.locator(`[data-card="ns:${richNamespace}"]`).click();
      await expect.poll(() => levelOf(page)).toBe("groups");
      await waitDrawn(page);
      await note("namespace");
      await page.locator(`[data-card="res:${richFocus.replace(/^[^/]+\//, "Ingress/")}"], [data-card^="res:"]`).first().click();
      await expect.poll(() => levelOf(page)).toBe("focus");
      await waitDrawn(page);
      await note("next");
      await page.goBack();
      await page.waitForTimeout(500); // testlint:allow let the router settle after history navigation
      await note("back");
      await page.goForward();
      await page.waitForTimeout(500); // testlint:allow let the router settle after history navigation
      await note("forward");
    } finally {
      writeResult("navigation.json", history);
      await context.close();
    }
    const byStep = Object.fromEntries(history.map((h) => [h.step, h]));
    expect(byStep.back.url, "Back returns to the previous level").toBe(byStep.namespace.url);
    expect(byStep.forward.url, "Forward returns to the next level").toBe(byStep.next.url);
  });
});

// ------------------------------------------------------------------ workload shapes (fakekube -shapes)
const shapesCluster = (process.env.E2E_TOPOLOGY_SHAPES_CLUSTER ?? "").trim();
const shapesBase = richBase || (process.env.E2E_BASE_URL ?? "").trim();
test.describe("Kubernetes topology workload shapes", () => {
  test.skip(!shapesCluster || !shapesBase, "E2E_TOPOLOGY_SHAPES_CLUSTER not set");
  const open = async (browser: Browser, params: Record<string, string> = {}) => {
    const context = await browser.newContext({ baseURL: shapesBase, viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, colorScheme: "dark" });
    await themed(context, "dark");
    const page = await context.newPage();
    await page.goto("/agent/kubernetes");
    await signInWithGatewaySecret(page);
    await page.goto(topologyUrl(shapesCluster, params));
    await waitDrawn(page);
    return { context, page };
  };
  const filters = (page: Page) => page.getByRole("complementary", { name: "Topology filters" });
  const card = (page: Page, id: string) => page.locator(`[data-card="${id}"]`);

  test("a namespace that holds only a DaemonSet opens only while DaemonSet is shown", async ({ browser }) => {
    test.setTimeout(120_000);
    const { context, page } = await open(browser);
    try {
      const agents = card(page, "ns:node-agents");
      await expect(agents).toHaveAttribute("aria-disabled", "true");
      expect(await agents.evaluate((el) => el.tagName)).not.toBe("BUTTON");
      await agents.click({ force: true });
      expect(await levelOf(page)).toBe("namespaces");
      await shot(page, 1440, "dark", "shapes-daemonset-namespace-disabled");
      await filters(page).getByRole("button", { name: "DaemonSet", exact: true }).click();
      await expect(agents).not.toHaveAttribute("aria-disabled", "true");
      await agents.click();
      await expect.poll(() => levelOf(page)).toBe("groups");
      await waitDrawn(page);
      await page.locator('[data-card^="app:node-agents/"]').first().click();
      await waitDrawn(page);
      await expect(card(page, "res:DaemonSet/node-agents/log-shipper")).toContainText("3/3 ready");
    } finally {
      await context.close();
    }
  });

  test("a 500-Pod Deployment draws 30 Pods, broken first, and opens the rest in Workloads", async ({ browser }) => {
    test.setTimeout(120_000);
    const { context, page } = await open(browser, { level: "focus", ref: "Deployment/bulk/bulk-worker" });
    try {
      await expect(page.locator('[data-card^="res:Pod/"]')).toHaveCount(30);
      for (let i = 480; i < 492; i++) await expect(card(page, `res:Pod/bulk/bulk-worker-6c4f9d7b8-w${i}`)).toHaveCount(1);
      await expect(card(page, "res:Deployment/bulk/bulk-worker")).toContainText("488/500 ready");
      await shot(page, 1440, "dark", "shapes-500-pods-focus");
      await page.getByRole("button", { name: "+470 more Pods, open in Workloads" }).click();
      await expect(page.getByText("Owner: Deployment/bulk-worker")).toBeVisible({ timeout: 20_000 });
      await expect(page.getByText(/checkout|web-/).first()).toHaveCount(0);
      await expect(page.getByText(/bulk-worker-6c4f9d7b8-w\d{3}/).first()).toBeVisible({ timeout: 20_000 });
      await shot(page, 1440, "dark", "shapes-500-pods-workloads");
    } finally {
      await context.close();
    }
  });

  test("a Deployment's chain follows the ReplicaSet filter and folds shared config", async ({ browser }) => {
    test.setTimeout(120_000);
    const { context, page } = await open(browser, { level: "focus", ref: "Deployment/storefront/web" });
    try {
      await expect(page.locator('[data-card^="res:Pod/storefront/web-"]')).toHaveCount(3);
      await expect(page.locator('[data-card^="res:ReplicaSet/"]')).toHaveCount(0);
      // ConfigMap is off by default, so the shared config card is too; shown, it folds all three.
      await expect(card(page, "shared:storefront")).toHaveCount(0);
      await filters(page).getByRole("button", { name: "ConfigMap", exact: true }).click();
      await expect(card(page, "shared:storefront")).toContainText("Shared config (3)");
      await expect(page.locator('[data-card^="res:ConfigMap/"]')).toHaveCount(0);
      await filters(page).getByRole("button", { name: "ReplicaSet", exact: true }).click();
      await expect(page.locator('[data-card^="res:ReplicaSet/storefront/web-"]')).toHaveCount(1);
      await expect(card(page, "older:Deployment/storefront/web")).toContainText("9 older revisions");
      await expect(page.locator('[data-card^="res:Pod/storefront/web-"]')).toHaveCount(3);
      await shot(page, 1440, "dark", "shapes-replicaset-chain");
    } finally {
      await context.close();
    }
  });
});

// ------------------------------------------------------------------ the production-size clusters
test.describe("Kubernetes topology on large clusters", () => {
  test.skip(scaleClusters.length === 0, "E2E_TOPOLOGY_SCALE_CLUSTERS not set");
  test.use({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });

  test("first map in 1.5 s, no 413, at most 5,000 cards an answer", async ({ page }) => {
    test.setTimeout(600_000);
    const answers: Array<{ url: string; status: number; cards: number | null; truncated: boolean }> = [];
    page.on("response", async (response) => {
      const url = new URL(response.url());
      if (url.pathname !== "/api/admin/kubernetes/topology") return;
      let cards: number | null = null, truncated = false;
      try { const json = await response.json(); cards = json.cards?.length ?? null; truncated = Boolean(json.truncated); } catch { /* not JSON */ }
      answers.push({ url: url.search, status: response.status(), cards, truncated });
    });
    // The first card's time from navigation start, for the cold deep links.
    await page.addInitScript(() => {
      const w = window as unknown as { __firstCard?: number };
      new MutationObserver((_, observer) => { if (document.querySelector("[data-card]")) { w.__firstCard = performance.now(); observer.disconnect(); } }).observe(document, { subtree: true, childList: true });
    });
    await openApp(page, "/agent/kubernetes");
    const opens: Array<{ cluster: string; kind: string; ms: number; cards: number }> = [];
    for (const cluster of scaleClusters) {
      for (let i = 0; i < (cluster === scaleClusters[0] ? 10 : 3); i++) {
        // From the Overview, as a user does: click the Topology tab and time the first card drawn.
        await page.goto(`/agent/kubernetes?cluster=${encodeURIComponent(cluster)}`);
        await expect(page.getByRole("region", { name: "Cluster health", exact: true })).toBeVisible({ timeout: 30_000 });
        await page.evaluate(() => {
          const w = window as unknown as { __topo: { t0: number; t1?: number } };
          w.__topo = { t0: 0 };
          document.addEventListener("click", () => {
            w.__topo.t0 = performance.now();
            new MutationObserver((_, observer) => { if (document.querySelector("[data-card]")) { w.__topo.t1 = performance.now(); observer.disconnect(); } }).observe(document.body, { subtree: true, childList: true });
          }, { capture: true, once: true });
        });
        await page.getByRole("tab", { name: "Topology" }).click();
        await waitDrawn(page);
        const t = await page.evaluate(() => (window as unknown as { __topo: { t0: number; t1: number } }).__topo);
        opens.push({ cluster, kind: "tab-from-overview", ms: Math.round(t.t1 - t.t0), cards: await page.locator("[data-card]").count() });
      }
      // A cold deep link: a fresh page straight to the map.
      for (let i = 0; i < 3; i++) {
        await page.goto(topologyUrl(cluster));
        await waitDrawn(page);
        const ms = await page.evaluate(() => (window as unknown as { __firstCard?: number }).__firstCard ?? NaN);
        opens.push({ cluster, kind: "deep-link-from-navigation-start", ms: Math.round(ms), cards: await page.locator("[data-card]").count() });
      }
      // The largest namespace's apps.
      const largest = await page.evaluate(async (c) => {
        const r = await fetch(`/api/admin/kubernetes/topology?cluster=${encodeURIComponent(c)}&level=namespaces`);
        const j = await r.json();
        return (j.cards as Array<{ namespace: string; counts?: Record<string, number> }>).sort((a, b) => (b.counts?.Pod ?? 0) - (a.counts?.Pod ?? 0))[0].namespace;
      }, cluster);
      await page.goto(topologyUrl(cluster, { level: "groups", namespace: largest }));
      await waitDrawn(page);
      opens.push({ cluster, kind: `groups ${largest}`, ms: NaN, cards: await page.locator("[data-card]").count() });
    }
    await shot(page, 1440, "dark", "large-cluster-groups");
    const tab = opens.filter((o) => o.kind === "tab-from-overview" && o.cluster === scaleClusters[0]).map((o) => o.ms);
    const cold = opens.filter((o) => o.kind === "deep-link-from-navigation-start").map((o) => o.ms);
    const summary = { coldP95: percentile(cold, 95), coldMax: Math.max(...cold), p50: percentile(tab, 50), p95: percentile(tab, 95), max: Math.max(...tab), n: tab.length, maxCards: Math.max(...opens.map((o) => o.cards), ...answers.map((a) => a.cards ?? 0)), statuses: [...new Set(answers.map((a) => a.status))], truncated: answers.filter((a) => a.truncated).length };
    writeResult("large-clusters.json", { summary, opens, answers });
    console.log(`TOPOLOGY first map ${scaleClusters[0]}: p50 ${summary.p50} p95 ${summary.p95} max ${summary.max} ms over ${summary.n}; statuses ${summary.statuses.join(",")}; max cards ${summary.maxCards}`);
    expect(summary.p95).toBeLessThanOrEqual(1500);
    expect(answers.filter((a) => a.status === 413)).toEqual([]);
    expect(summary.maxCards).toBeLessThanOrEqual(5000);
  });

  test("ten refreshes with no change keep every card where it was", async ({ page }) => {
    test.setTimeout(300_000);
    await openApp(page, "/agent/kubernetes");
    const cluster = scaleClusters[0];
    const runs: Array<Record<string, string>> = [];
    const views = [{}, { level: "groups", namespace: "team-01" }];
    const result: Record<string, { distinct: number; cards: number }> = {};
    for (const params of views) {
      const positions: string[] = [];
      for (let i = 0; i < 11; i++) {
        if (i === 0) await page.goto(topologyUrl(cluster, params as Record<string, string>));
        else await page.reload();
        await waitDrawn(page);
        const p = await page.evaluate(() => Object.fromEntries(Array.from(document.querySelectorAll<HTMLElement>(".react-flow__node")).map((el) => [el.getAttribute("data-id") ?? "", el.style.transform]).sort()));
        runs.push(p);
        positions.push(JSON.stringify(p));
      }
      result[JSON.stringify(params)] = { distinct: new Set(positions).size, cards: Object.keys(JSON.parse(positions[0])).length };
    }
    writeResult("stable-layout.json", { result, runs });
    for (const [view, r] of Object.entries(result)) expect(r.distinct, `${view}: positions over 11 loads`).toBe(1);
  });

  test("the Overview loads no map library; the Topology tab does", async ({ browser }) => {
    test.setTimeout(120_000);
    // A fresh context: an empty HTTP cache, so every chunk the Overview needs is fetched.
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, colorScheme: "dark" });
    const page = await context.newPage();
    await openApp(page, "/agent/kubernetes");
    const chunks: Array<{ phase: string; file: string; bytes: number }> = [];
    let phase = "overview";
    page.on("response", async (response) => {
      const url = new URL(response.url());
      if (!url.pathname.startsWith("/assets/") || !url.pathname.endsWith(".js")) return;
      const body = await response.body().catch(() => Buffer.alloc(0));
      chunks.push({ phase, file: url.pathname.replace("/assets/", ""), bytes: body.length });
    });
    await page.goto(`/agent/kubernetes?cluster=${encodeURIComponent(scaleClusters[0])}`);
    await expect(page.getByRole("region", { name: "Cluster health", exact: true })).toBeVisible({ timeout: 30_000 });
    if (page.url().includes("login")) await signInWithGatewaySecret(page);
    await expect(page.locator("[data-mini-map]")).toBeVisible();
    await expect(page.locator('[data-mini-map][aria-busy="true"]')).toHaveCount(0, { timeout: 20_000 });
    await page.waitForTimeout(2000); // testlint:allow live streams keep the network busy; a short settle lets late chunks arrive
    const mini = await page.locator("[data-mini-map]").boundingBox();
    await page.locator("[data-mini-map]").scrollIntoViewIfNeeded();
    await page.locator("[data-mini-map]").locator("xpath=ancestor::section[1]").screenshot({ path: capturePath(surface, 1440, "dark", "overview-mini-map"), animations: "disabled" });
    phase = "topology";
    await page.locator("[data-mini-map]").getByRole("button", { name: "Open the map", exact: true }).click();
    await waitDrawn(page);
    await page.waitForTimeout(2000); // testlint:allow live streams keep the network busy; a short settle lets late chunks arrive
    const overview = chunks.filter((c) => c.phase === "overview");
    const reactFlowOnOverview = overview.filter((c) => /KubernetesTopologyPage/.test(c.file));
    writeResult("bundle.json", { chunks, mini, overviewTotal: overview.reduce((s, c) => s + c.bytes, 0) });
    console.log(`BUNDLE overview ${overview.length} chunks ${overview.reduce((s, c) => s + c.bytes, 0)} B; topology adds ${chunks.filter((c) => c.phase === "topology").map((c) => `${c.file} ${c.bytes} B`).join(", ")}`);
    expect(reactFlowOnOverview).toEqual([]);
    expect(chunks.some((c) => c.phase === "topology" && /KubernetesTopologyPage/.test(c.file))).toBe(true);
    expect(await levelOf(page)).toBe("namespaces");
    await context.close();
  });

  test("after a restart the map says it is checking access, then draws", async ({ page, baseURL }) => {
    test.skip(process.env.E2E_TOPOLOGY_RESTART !== "1" || !process.env.HARNESS_DIR, "E2E_TOPOLOGY_RESTART not set: restarts the harness app");
    test.setTimeout(240_000);
    const cluster = scaleClusters[0];
    await openApp(page, "/agent/kubernetes");
    await page.goto(`/agent/kubernetes?cluster=${encodeURIComponent(cluster)}`);
    await expect(page.getByRole("region", { name: "Cluster health", exact: true })).toBeVisible({ timeout: 30_000 });
    const { spawn } = await import("node:child_process");
    const logFile = path.join(process.env.HARNESS_LOG_DIR || harnessResultsDir(), "topology-restart.log");
    const out = fs.openSync(logFile, "a");
    const restart = spawn("bash", [path.join(process.env.HARNESS_DIR!, "tests", "kubernetes", "overview-first-load.sh"), "restart-visits", "1", cluster, "--hold-api", "10000"], { stdio: ["ignore", out, out], env: process.env });
    const exited = new Promise<number>((resolve) => restart.on("exit", (code) => resolve(code ?? -1)));
    const restarted = path.join(harnessResultsDir(), "restart.json");
    const before = fs.existsSync(restarted) ? fs.statSync(restarted).mtimeMs : 0;
    let sawDown = false;
    const healthy = async () => { try { return (await fetch(`${baseURL}/healthz`, { signal: AbortSignal.timeout(1000) })).ok; } catch { return false; } };
    await expect.poll(async () => { const up = await healthy(); sawDown ||= !up; return up && (sawDown || (fs.existsSync(restarted) && fs.statSync(restarted).mtimeMs > before)); }, { timeout: 120_000, intervals: [50] }).toBe(true);
    const started = Date.now();
    const reads: Array<{ path: string; sent: number; answered?: number; status?: number }> = [];
    page.on("request", (r) => { const u = new URL(r.url()); if (u.pathname.startsWith("/api/")) reads.push({ path: u.pathname + (u.searchParams.get("level") ? `?level=${u.searchParams.get("level")}` : ""), sent: Date.now() - started }); });
    page.on("response", (r) => { const u = new URL(r.url()); const e = [...reads].reverse().find((x) => x.path.startsWith(u.pathname) && x.answered === undefined); if (e) { e.answered = Date.now() - started; e.status = r.status(); } });
    // A fresh page load, so no earlier map is held in the tab.
    await page.goto(topologyUrl(cluster));
    await expect(page.getByText("Checking access to stored data…")).toBeVisible({ timeout: 20_000 });
    const warmingAt = Date.now() - started;
    const checkingLines = await page.getByText(/Checking access/).count();
    await shot(page, 1440, "dark", "warming");
    await waitDrawn(page);
    const drawnAt = Date.now() - started;
    expect(await exited).toBe(0);
    const firstTopology = reads.find((r) => r.path.startsWith("/api/admin/kubernetes/topology"));
    const firstOverview = reads.find((r) => r.path === "/api/admin/kubernetes/overview");
    writeResult("warming.json", { warmingAt, drawnAt, checkingLines, reads });
    expect(checkingLines, "one checking line").toBe(1);
    expect(firstTopology && firstOverview && firstTopology.sent <= (firstOverview.answered ?? Infinity), "the topology read starts before the overview answers").toBe(true);
    expect(await page.locator("[data-failed], [data-store-fault]").count()).toBe(0);
  });

  // A fakekube fleet (E2E_TOPOLOGY_FAKE_STACK: the stack folder with fleet/ready.json and
  // fakekube/<cluster>/ca.crt) lets the test delete the focused Pod as a controller would.
  test("a focused Deployment deleted while the map is open says it is gone", async ({ page }) => {
    const stack = (process.env.E2E_TOPOLOGY_FAKE_STACK ?? "").trim();
    test.skip(!stack, "E2E_TOPOLOGY_FAKE_STACK not set");
    test.setTimeout(420_000);
    const cluster = scaleClusters[0];
    await openApp(page, "/agent/kubernetes");
    const found = await page.evaluate(async (c) => (await (await fetch(`/api/admin/kubernetes/topology/search?cluster=${c}&q=svc-`)).json()).items as Array<{ ref: string; kind: string; namespace: string; name: string }>, cluster);
    const pod = found.find((i) => i.kind === "Deployment");
    expect(pod, "a Deployment to focus").toBeTruthy();
    await page.goto(topologyUrl(cluster, { level: "focus", namespace: pod!.namespace, ref: pod!.ref }));
    await waitDrawn(page);
    const ready = JSON.parse(fs.readFileSync(path.join(stack, "fleet", "ready.json"), "utf8")) as { clusters: Array<{ id: string; port: number }> };
    const port = ready.clusters.find((c) => c.id === cluster)!.port;
    const body = JSON.stringify({ operation: "delete", resource: "deployments", namespace: pod!.namespace, name: pod!.name });
    const status = await new Promise<number>((resolve, reject) => {
      const req = https.request({ host: "127.0.0.1", port, method: "POST", path: "/_fake/mutate", ca: fs.readFileSync(path.join(stack, "fakekube", cluster, "ca.crt")), servername: "localhost", headers: { "content-type": "application/json", "content-length": Buffer.byteLength(body) } }, (res) => { res.resume(); res.on("end", () => resolve(res.statusCode ?? 0)); });
      req.on("error", reject);
      req.end(body);
    });
    expect(status).toBe(200);
    const started = Date.now();
    // When the server itself first answers "gone", read beside the page (once a second).
    let serverGoneAfterMs: number | null = null;
    const probe = (async () => {
      while (serverGoneAfterMs === null && Date.now() - started < 60_000) {
        const r = await page.request.get(`/api/admin/kubernetes/topology?cluster=${cluster}&level=focus&ref=${encodeURIComponent(pod!.ref)}`);
        if (r.status() === 404) serverGoneAfterMs = Date.now() - started;
        else await new Promise((resolve) => setTimeout(resolve, 1000)); // testlint:allow a once-a-second probe of the server, beside the page under test
      }
    })();
    // Nothing is clicked: the page learns of the change on its own.
    await expect(page.locator("[data-deleted]")).toBeVisible({ timeout: 60_000 });
    const shownAfterMs = Date.now() - started;
    await probe;
    writeResult("deleted-pod.json", { pod, shownAfterMs, serverGoneAfterMs });
    console.log(`DELETED server gone at ${serverGoneAfterMs} ms, page at ${shownAfterMs} ms`);
    await shot(page, 1440, "dark", "focus-deleted");
    await expect(page.locator("[data-deleted]")).toContainText("No longer in this cluster");
    await page.locator("[data-deleted]").getByRole("button").click();
    await expect.poll(() => levelOf(page)).toBe("groups");
  });

  test("draws no warning line for kinds the cluster does not serve", async ({ page }) => {
    await openApp(page, topologyUrl(scaleClusters[0]));
    await waitDrawn(page);
    await expect(topology(page).getByText(/^Not installed:/)).toHaveCount(0);
    await expect(page.locator("[data-absent-kinds]")).toHaveCount(0);
    await shot(page, 1440, "dark", "large-cluster-namespaces-not-installed");
  });
});

// ------------------------------------------------------------------ states
test.describe("Kubernetes topology states", () => {
  test.skip(!richBase || !richCluster, "E2E_TOPOLOGY_RICH_BASE_URL and E2E_TOPOLOGY_RICH_CLUSTER not set");
  // E2E_TOPOLOGY_DOCS=1 adds the light desktop view used by the documentation.
  const stateViews: Array<readonly [{ width: number; height: number }, "light" | "dark"]> = [[viewports[0], "dark"], [viewports[1], "light"], ...(process.env.E2E_TOPOLOGY_DOCS === "1" ? [[viewports[0], "light"] as const] : [])];
  for (const [viewport, theme] of stateViews) {
    test(`a crowded namespace draws whole, filtered by the panel ${viewport.width} ${theme}`, async ({ browser }) => {
      const namespace = (process.env.E2E_TOPOLOGY_CROWDED_NAMESPACE ?? "").trim();
      test.skip(!namespace, "E2E_TOPOLOGY_CROWDED_NAMESPACE not set");
      test.setTimeout(180_000);
      const { context, page } = await richContext(browser, viewport, theme);
      const record: Record<string, unknown> = {};
      let reads = 0;
      page.on("request", (request) => {
        if (new URL(request.url()).pathname === "/api/admin/kubernetes/topology") reads++;
      });
      try {
        // Every app is drawn, fitted to the pane: no too-many box and no "Not read" line.
        await page.goto(topologyUrl(richCluster, { level: "groups", namespace, show: "map" }));
        await waitDrawn(page);
        await expect(page.locator("[data-too-many]")).toHaveCount(0);
        await expect(topology(page).getByText(/^Not read:/)).toHaveCount(0);
        const count = page.locator("[data-shown-count]");
        record.shownCount = await count.innerText();
        expect(record.shownCount).toMatch(/^([\d,]+ apps, [\d,]+ of [\d,]+ resources shown|Showing [\d,]+ of [\d,]+ apps)$/);
        record.zoom = await page.locator("[data-zoom-percent]").innerText();
        // Zoomed out this far, apps are plain tiles; broken ones keep their names.
        record.tiles = await page.locator("[data-tile]").count();
        record.brokenNames = await page.locator("[data-tile-broken] [data-tile-name]").allInnerTexts();
        expect(record.tiles as number).toBeGreaterThan(0);

        const panel = page.getByRole("complementary", { name: "Topology filters" });
        // The panel opens on desktop and starts folded on a phone.
        if (viewport.width < 640) await panel.getByRole("button", { name: "Expand filters" }).click();
        for (const kind of ["Ingress", "Gateway", "HTTPRoute", "Service", "Deployment", "Pod"]) await expect(panel.getByRole("button", { name: kind, exact: true })).toHaveAttribute("aria-pressed", "true");
        // A kind that cannot be read has no toggle.
        record.noAccess = await panel.locator("[data-no-access]").evaluateAll((rows) => rows.map((r) => ({ kind: r.getAttribute("data-kind-row"), buttons: r.querySelectorAll("button").length })));
        expect((record.noAccess as Array<{ buttons: number }>).every((r) => r.buttons === 0)).toBe(true);
        record.axe = await axe(page, 'section[aria-label="Kubernetes topology"]');
        // The pointer, left where sign-in clicked, would name the tile under it.
        await page.mouse.move(0, 0);
        await expect(page.locator("[data-tile]:not([data-tile-broken]) [data-tile-name]:visible")).toHaveCount(0);
        await shot(page, viewport.width, theme, "crowded-apps");

        // Toggles filter the answer already read: no new read.
        const before = reads;
        await expect(panel.getByRole("button", { name: "ConfigMap", exact: true })).toHaveAttribute("aria-pressed", "false");
        await panel.getByRole("button", { name: "ConfigMap", exact: true }).click();
        await expect.poll(() => new URL(page.url()).searchParams.get("kinds") ?? "").toContain("ConfigMap");
        await expect(panel.getByRole("button", { name: "ConfigMap", exact: true })).toHaveAttribute("aria-pressed", "true");
        await panel.getByRole("button", { name: "Hide all", exact: true }).click();
        // A cut answer names its cards; otherwise none of the resources are drawn now.
        if (!String(record.shownCount).startsWith("Showing")) await expect(count).toContainText(" 0 of ");
        await panel.getByRole("button", { name: "Show all", exact: true }).click();
        await expect.poll(() => new URL(page.url()).searchParams.get("kinds")).toBe("all");
        record.readsDuringToggles = reads - before;
        expect(reads - before).toBe(0);
        await shot(page, viewport.width, theme, "crowded-apps-all-kinds");

        // The pan arrows move the map; collapse gives the map the panel's room.
        if (viewport.width >= 640) {
          const pane = page.locator(".react-flow__viewport");
          const start = await pane.getAttribute("style");
          await page.getByRole("button", { name: "Pan topology right" }).click();
          await expect.poll(() => pane.getAttribute("style")).not.toBe(start);
          await panel.getByRole("button", { name: "Collapse filters" }).click();
          await expect(panel.locator("[data-kind-row]")).toHaveCount(0);
          await shot(page, viewport.width, theme, "crowded-apps-filters-collapsed");
          await panel.getByRole("button", { name: "Expand filters" }).click();
        }
      } finally {
        writeResult(`crowded-${viewport.width}-${theme}.json`, record);
        await context.close();
      }
      expect(((record.axe as Array<{ impact: string }> | null) ?? []).filter((v) => ["serious", "critical"].includes(v.impact))).toEqual([]);
    });

    test(`a focus resource deleted while open ${viewport.width} ${theme}`, async ({ browser }) => {
      const kubeconfig = (process.env.E2E_TOPOLOGY_KUBECONFIG ?? "").trim();
      const kubeContext = (process.env.E2E_TOPOLOGY_KUBE_CONTEXT ?? "").trim();
      test.skip(!kubeconfig || !kubeContext, "E2E_TOPOLOGY_KUBECONFIG not set");
      test.setTimeout(720_000);
      const name = `topology-gone-${viewport.width}-${theme}`;
      const kubectl = (...args: string[]) => execFileSync("kubectl", ["--kubeconfig", kubeconfig, "--context", kubeContext, ...args], { encoding: "utf8" });
      kubectl("-n", richNamespace, "create", "configmap", name, "--from-literal=k=v");
      const { context, page } = await richContext(browser, viewport, theme);
      try {
        await expect.poll(async () => (await page.request.get(`/api/admin/kubernetes/topology/search?cluster=${richCluster}&q=${name}`)).json().then((j) => j.items?.length ?? 0), { timeout: 330_000, intervals: [3000] }).toBeGreaterThan(0);
        await page.goto(topologyUrl(richCluster, { level: "focus", ref: `ConfigMap/${richNamespace}/${name}`, show: "map" }));
        await waitDrawn(page);
        kubectl("-n", richNamespace, "delete", "configmap", name);
        const started = Date.now();
        // The page learns of the change on its own (commit feed or refresh); nothing is clicked.
        await expect(page.locator("[data-deleted]")).toBeVisible({ timeout: 330_000 });
        writeResult(`deleted-focus-${viewport.width}-${theme}.json`, { shownAfterMs: Date.now() - started });
        await shot(page, viewport.width, theme, "focus-deleted");
        await page.locator("[data-deleted]").getByRole("button").click();
        await expect.poll(() => levelOf(page)).toBe("groups");
      } finally {
        try { kubectl("-n", richNamespace, "delete", "configmap", name, "--ignore-not-found"); } catch { /* already gone */ }
        await context.close();
      }
    });

    test(`a deep link to a resource that is gone ${viewport.width} ${theme}`, async ({ browser }) => {
      const { context, page } = await richContext(browser, viewport, theme);
      try {
        await page.goto(topologyUrl(richCluster, { level: "focus", namespace: richNamespace, ref: `Deployment/${richNamespace}/no-such-deployment`, show: "map" }));
        await expect(page.locator("[data-deleted]")).toBeVisible({ timeout: 20_000 });
        await expect(page.locator("[data-deleted]")).toContainText("No longer in this cluster");
        await shot(page, viewport.width, theme, "focus-gone-deep-link");
        await page.locator("[data-deleted]").getByRole("button").click();
        await expect.poll(() => levelOf(page)).toBe("groups");
      } finally {
        await context.close();
      }
    });

    // The two cross-namespace notes are drawn from the answer; the live
    // answer is given them in the browser (fixture-modified) when the
    // cluster's reader cannot produce them.
    test(`other namespaces and unread inbound links render ${viewport.width} ${theme}`, async ({ browser }) => {
      const { context, page } = await richContext(browser, viewport, theme);
      try {
        await page.route((url) => url.pathname === "/api/admin/kubernetes/topology" && url.searchParams.get("level") === "groups", async (route) => {
          const response = await route.fetch();
          // A read the page has already dropped (a newer one replaced it) has no body left to rewrite.
          const json = await response.json().catch(() => null);
          if (!json) return;
          const ns = json.namespace;
          const other = { id: `notread:${ns}/~other-namespaces`, type: "not_read", namespace: ns, name: "Other namespaces", broken: 0, reason: "namespace_not_readable" };
          const target = json.cards.find((c: { type: string }) => c.type === "group" || c.type === "resource");
          json.cards = [...json.cards, other].sort((a: { id: string }, b: { id: string }) => a.id.localeCompare(b.id));
          if (target) json.edges = [...json.edges, { id: `${other.id}>${target.id}:routes-to`, from: other.id, to: target.id, type: "routes-to", count: 2, not_read: true }];
          json.not_read = [...(json.not_read ?? []), { kind: "~other-namespaces", reason: "cluster_permission_denied" }];
          // The assertions below still fail if no rewritten answer reaches the map.
          await route.fulfill({ response, json }).catch(() => {});
        });
        await page.goto(topologyUrl(richCluster, { level: "groups", namespace: richNamespace, show: "map" }));
        await waitDrawn(page);
        await expect(page.locator(`[data-card="notread:${richNamespace}/~other-namespaces"]`)).toContainText("Other namespaces (not readable)");
        // The card says it; no warning line repeats it.
        await expect(topology(page).getByText("Links from other namespaces couldn't be read")).toHaveCount(0);
        const geometry = await mapGeometry(page);
        writeResult(`cross-namespace-notes-${viewport.width}-${theme}.json`, { geometry });
        await shot(page, viewport.width, theme, "other-namespaces-fixture");
        expect(geometry.overlaps).toEqual([]);
      } finally {
        await context.close();
      }
    });
  }
});
