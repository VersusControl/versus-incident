// @vitest-environment jsdom
import "@/components/topology/flowTestEnv";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, useLocation, useNavigate } from "react-router-dom";
import { api } from "@/lib/api";
import { useKubernetesCommitEvents } from "@/lib/useKubernetesCluster";
import { ToastCtx } from "@/components/toastContext";
import type { KubernetesTopologyCard, KubernetesTopologyEdge, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import * as kindFilter from "./kindFilter";
import { KubernetesTopologyPage } from "./KubernetesTopologyPage";
import { KubernetesTopology } from "./KubernetesTopology";
import { DRAWER_WIDTH } from "@/components/topology/viewport";

vi.mock("./kindFilter", async (load) => {
  const actual = await load<typeof import("./kindFilter")>();
  return { ...actual, filterView: vi.fn(actual.filterView) };
});

type Answer = { status?: number; body: unknown };
let answer: (url: URL) => Answer | Promise<Answer>;
const calls: URL[] = [];
let location = "";
let go: (delta: number) => void = () => undefined;

function Probe() {
  const l = useLocation();
  location = l.search;
  const navigate = useNavigate();
  go = (delta) => void navigate(delta);
  return null;
}

/** The page's live commit feed, as the Kubernetes page runs it. */
function Feed() {
  useKubernetesCommitEvents(true);
  return null;
}

beforeEach(() => {
  calls.length = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string) => {
      const url = new URL(input, "http://versus.test");
      calls.push(url);
      const a = await answer(url);
      return new Response(JSON.stringify(a.body), { status: a.status ?? 200, headers: { "Content-Type": "application/json" } });
    }),
  );
  phone(false);
});

// `phone()` and `wide()` replace the window's media query; each test ends with the original back.
const originalMatchMedia = Object.getOwnPropertyDescriptor(window, "matchMedia");

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  if (originalMatchMedia) Object.defineProperty(window, "matchMedia", originalMatchMedia);
  else Reflect.deleteProperty(window, "matchMedia");
});

function phone(on: boolean) {
  Object.defineProperty(window, "matchMedia", {
    configurable: true,
    value: (q: string) => ({ matches: on && q.includes("max-width: 639px"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
  });
}

const sync = { state: "ready", age_s: 0, partial: false };
const ns = (name: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => ({ id: `ns:${name}`, type: "namespace", name, namespace: name, counts: { Pod: 4, Deployment: 2 }, health: "ok", broken: 0, ...extra });
const app = (namespace: string, key: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => ({ id: `app:${namespace}/${key}`, type: "group", name: key, namespace, group: key, key_source: "part-of", health: "ok", broken: 0, counts: { Deployment: 1, Pod: 3 }, ...extra });
const res = (kind: string, name: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => {
  const namespace = extra.namespace ?? "shop";
  return { id: `res:${kind}/${namespace}/${name}`, type: "resource", kind, name, namespace, ref: `${kind}/${namespace}/${name}`, health: "ok", broken: 0, ...extra };
};
const notRead = (namespace: string, kind: string, reason: string): KubernetesTopologyCard => ({ id: `notread:${namespace}/${kind}`, type: "not_read", kind, name: kind, namespace, reason, broken: 0 });
const line = (from: string, to: string, type: KubernetesTopologyEdge["type"], extra: Partial<KubernetesTopologyEdge> = {}): KubernetesTopologyEdge => ({ id: `${from}>${to}:${type}`, from, to, type, count: 1, ...extra });
const answerOf = (v: Omit<KubernetesTopologyView, "not_read" | "sync"> & Partial<KubernetesTopologyView>): KubernetesTopologyView => ({ not_read: [], sync, ...v });

function namespacesView(): KubernetesTopologyView {
  return answerOf({
    level: "namespaces",
    cluster_wide: true,
    cards: [ns("edge"), ns("payments"), ns("shop", { health: "critical", broken: 2 })],
    edges: [line("ns:edge", "ns:shop", "routes-to"), line("ns:shop", "ns:payments", "routes-to", { count: 3 })],
  });
}

function groupsView(group?: string): KubernetesTopologyView {
  if (group)
    return answerOf({
      level: "groups",
      namespace: "shop",
      group,
      cards: [res("ConfigMap", "web-config", { group }), res("Deployment", "web", { group, collapsed: { count: 3, kinds: { Pod: 3 }, health: "ok" }, replicas: { ready: 3, desired: 3 } }), res("Service", "web", { group })],
      edges: [line("res:Service/shop/web", "res:Deployment/shop/web", "exposes"), line("res:ConfigMap/shop/web-config", "res:Deployment/shop/web", "configures")],
    });
  return answerOf({
    level: "groups",
    namespace: "shop",
    cards: [app("shop", "web"), app("shop", "worker", { key_source: "owner" }), app("shop", "~unattached", { key_source: "unattached", counts: { ConfigMap: 2, Secret: 1 } }), res("Ingress", "public", { group: "web" })],
    edges: [line("res:Ingress/shop/public", "app:shop/web", "routes-to"), line("app:shop/web", "app:shop/worker", "uses")],
  });
}

const REF = "Deployment/shop/web";
const HUB = `res:${REF}`;
function focusView(ref = REF): KubernetesTopologyView {
  return answerOf({
    level: "focus",
    namespace: "shop",
    ref,
    cards: [
      res("Deployment", "web", { health: "warning", collapsed: { count: 4, kinds: { ReplicaSet: 1, Pod: 3 }, health: "ok" } }),
      res("HorizontalPodAutoscaler", "web"),
      res("Ingress", "public"),
      res("Service", "billing", { namespace: "payments", external: true, health: "" }),
      res("Service", "web"),
      notRead("shop", "Secret", "forbidden"),
    ],
    edges: [
      line("res:Ingress/shop/public", "res:Service/shop/web", "routes-to"),
      line("res:Service/shop/web", HUB, "exposes"),
      line("res:HorizontalPodAutoscaler/shop/web", HUB, "scales"),
      line(HUB, "res:Service/payments/billing", "uses"),
      line(HUB, "notread:shop/Secret", "uses", { not_read: true }),
    ],
    not_read: [{ kind: "Secret", reason: "forbidden" }],
  });
}

function byLevel(url: URL): Answer {
  if (url.pathname.endsWith("/topology/search")) {
    const q = url.searchParams.get("q") ?? "";
    const items = [
      { ref: "Deployment/shop/web", kind: "Deployment", namespace: "shop", name: "web" },
      { ref: "Service/shop/web", kind: "Service", namespace: "shop", name: "web" },
      { ref: "Deployment/payments/billing", kind: "Deployment", namespace: "payments", name: "billing" },
    ].filter((i) => i.name.includes(q));
    return { body: { items, truncated: false, sync } };
  }
  const level = url.searchParams.get("level");
  if (level === "groups") return { body: groupsView(url.searchParams.get("group") ?? undefined) };
  if (level === "focus") return { body: focusView(url.searchParams.get("ref") ?? REF) };
  return { body: namespacesView() };
}

function draw(search = "", onSelectResource = vi.fn(), feed = false) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const view = render(
    <QueryClientProvider client={client}>
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <MemoryRouter initialEntries={["/agent/kubernetes", `/agent/kubernetes?view=topology${search}`]} initialIndex={1}>
          <Probe />
          {feed && <Feed />}
          <KubernetesTopologyPage onSelectResource={onSelectResource} />
        </MemoryRouter>
      </ToastCtx.Provider>
    </QueryClientProvider>,
  );
  return { client, onSelectResource, ...view };
}

const params = () => new URLSearchParams(location);
const topologyCalls = () => calls.filter((u) => u.pathname === "/api/admin/kubernetes/topology");
const lastCall = () => topologyCalls()[topologyCalls().length - 1];
const crumbs = () => [...screen.getByRole("navigation", { name: "Topology path" }).querySelectorAll("li:not([aria-hidden])")].map((li) => li.textContent);
const card = (id: string) => document.querySelector(`[data-card="${id}"]`) as HTMLElement;
const positions = () => Object.fromEntries([...document.querySelectorAll(".react-flow__node")].map((n) => [n.getAttribute("data-id"), (n as HTMLElement).style.transform]));

const at = (ref: string) => `&level=focus&namespace=shop&ref=${encodeURIComponent(ref)}`;

describe("levels", () => {
  it("draws one card per namespace as a button that opens its apps", async () => {
    answer = byLevel;
    draw();
    const shop = await screen.findByRole("button", { name: "shop Pod 4 · Deployment 2 2 broken, open namespace, critical" });
    expect(screen.getByRole("button", { name: /^payments\b.*, open namespace$/ })).toBeTruthy();
    expect(lastCall().searchParams.toString()).toBe("level=namespaces");
    expect(crumbs()).toEqual(["Cluster"]);
    // The bundled cross-namespace routes carry their count.
    expect(document.querySelector("[data-count-badge]")?.textContent).toBe("3");
    expect([...document.querySelectorAll("[data-legend] [data-key]")].map((k) => k.getAttribute("data-key"))).toEqual(["traffic"]);
    fireEvent.click(shop);
    await waitFor(() => expect(params().get("level")).toBe("groups"));
    expect(params().get("namespace")).toBe("shop");
    expect(params().get("view")).toBe("topology");
    await screen.findByRole("button", { name: /^web .*, open app$/ });
    expect(lastCall().searchParams.toString()).toBe("level=groups&namespace=shop");
  });

  it("opens an app from the apps of a namespace, and focuses on an entry point", async () => {
    answer = byLevel;
    draw("&level=groups&namespace=shop");
    await screen.findByRole("button", { name: /^web .*, open app$/ });
    expect(crumbs()).toEqual(["Cluster", "Namespace shop"]);
    // The namespace's unused config is one card, named for what it holds; with config kinds hidden it has nothing to open, so it is no button.
    expect(card("app:shop/~unattached").textContent).toContain("Unattached config and volumes");
    expect(card("app:shop/~unattached").tagName).toBe("DIV");
    expect(card("app:shop/~unattached").getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByRole("button", { name: /^Unattached config and volumes/ })).toBeNull();
    expect([...document.querySelectorAll("[data-legend] [data-key]")].map((k) => k.getAttribute("data-key")).sort()).toEqual(["config", "traffic"]);
    expect(document.querySelector('[data-link="app:shop/web>app:shop/worker"]')?.getAttribute("data-dash")).toBe("6 4");
    fireEvent.click(screen.getByRole("button", { name: /^web .*, open app$/ }));
    await waitFor(() => expect(params().get("group")).toBe("web"));
    await screen.findByRole("button", { name: /^web Deployment.*, focus$/ });
    expect(lastCall().searchParams.toString()).toBe("level=groups&namespace=shop&group=web");
    expect(crumbs()).toEqual(["Cluster", "Namespace shop", "App web"]);
    expect(card("res:Deployment/shop/web").textContent).toContain("Deployment · 3/3 ready");
    expect(document.querySelector('[data-link="res:Service/shop/web>res:Deployment/shop/web"]')?.getAttribute("data-kind")).toBe("traffic");
    fireEvent.click(screen.getByRole("button", { name: /^web Deployment.*, focus$/ }));
    await waitFor(() => expect(params().get("level")).toBe("focus"));
    expect(params().get("ref")).toBe(REF);
    expect(params().get("group")).toBe("web");
  });

  it("opens the unattached group by its key", async () => {
    answer = byLevel;
    draw("&level=groups&namespace=shop&kinds=all");
    fireEvent.click(await screen.findByRole("button", { name: /^Unattached config and volumes .*, open app$/ }));
    await waitFor(() => expect(params().get("group")).toBe("~unattached"));
    await waitFor(() => expect(lastCall().searchParams.get("group")).toBe("~unattached"));
    expect(crumbs()).toEqual(["Cluster", "Namespace shop", "App Unattached config and volumes"]);
  });

  it("names a card of configuration several apps share Shared config, not App, in the list and on the map", async () => {
    const shared = app("shop", "kube-root-ca.crt", { key_source: "self", counts: { ConfigMap: 1 } });
    const lone = app("shop", "edge-svc", { key_source: "self", counts: { Service: 1 } });
    answer = () => ({ body: answerOf({ level: "groups", namespace: "shop", cards: [app("shop", "web"), lone, shared], edges: [line("app:shop/kube-root-ca.crt", "app:shop/web", "configures")] }) });
    draw("&level=groups&namespace=shop&show=list&kinds=all");
    const table = await screen.findByRole("table");
    const kindOf = (name: string) => within(table).getByRole("button", { name }).closest("tr")?.children[1]?.textContent;
    expect(kindOf("kube-root-ca.crt")).toBe("Shared config");
    expect(kindOf("edge-svc")).toBe("Service");
    expect(kindOf("web")).toBe("App");
    fireEvent.click(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "Map" }));
    expect(await screen.findByRole("button", { name: /^kube-root-ca\.crt ConfigMap 1, open shared config$/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: /^web .*, open app$/ })).toBeTruthy();
  });

  it("focuses on one resource, its details in a labelled drawer that keyboard focus moves through", async () => {
    answer = byLevel;
    const { onSelectResource } = draw(`${at(REF)}&kinds=all`);
    const hub = await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(crumbs()).toEqual(["Cluster", "Namespace shop", "Deployment web"]);
    expect(lastCall().searchParams.toString()).toBe(`level=focus&namespace=shop&ref=${encodeURIComponent(REF)}`);
    // A kind not read is only a greyed row in the panel: no card and no line, even with every kind shown.
    expect(card("notread:shop/Secret")).toBeNull();
    expect(document.querySelector(`[data-link="${HUB}>notread:shop/Secret"]`)).toBeNull();
    expect(document.querySelector(`[data-link="res:HorizontalPodAutoscaler/shop/web>${HUB}"]`)?.getAttribute("data-kind")).toBe("owns");

    hub.focus();
    fireEvent.click(hub);
    const dialog = await screen.findByRole("dialog", { name: "web, Deployment" });
    await waitFor(() => expect(document.activeElement?.getAttribute("aria-label")).toBe("Close details"));
    expect(within(dialog).queryByRole("button", { name: "Focus here" })).toBeNull();
    fireEvent.click(within(dialog).getByRole("button", { name: "Details" }));
    expect(onSelectResource).toHaveBeenCalledWith({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "web" });
    fireEvent.keyDown(document.activeElement as Element, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(params().get("sel")).toBeNull();
    await waitFor(() => expect(document.activeElement?.getAttribute("data-card")).toBe(HUB));

    fireEvent.click(screen.getByRole("button", { name: "public Ingress, details" }));
    const other = await screen.findByRole("dialog", { name: "public, Ingress" });
    expect(within(other).queryByText("Hops")).toBeNull();
    fireEvent.click(within(other).getByRole("button", { name: "Focus here" }));
    await waitFor(() => expect(params().get("ref")).toBe("Ingress/shop/public"));
  });

  it("draws a resource in another namespace as an outside card that focuses in its own namespace", async () => {
    answer = byLevel;
    draw(`&level=focus&namespace=shop&group=web&ref=${encodeURIComponent(REF)}`);
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    const outside = card("res:Service/payments/billing");
    expect(outside.className).toContain("border-dashed");
    expect(outside.textContent).toContain("Outside");
    expect(outside.textContent).toContain("Service · payments");
    fireEvent.click(outside);
    const dialog = await screen.findByRole("dialog", { name: "billing, Service" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Focus here" }));
    await waitFor(() => expect(params().get("ref")).toBe("Service/payments/billing"));
    expect(params().get("namespace")).toBe("payments");
    expect(params().get("group")).toBeNull();
  });

  it("offers no hops switch, and asks for the direct view even from an older link that names hops", async () => {
    answer = byLevel;
    draw(`${at(REF)}&hops=3`);
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(screen.queryByRole("group", { name: "Hops" })).toBeNull();
    expect(screen.queryByText("Hops")).toBeNull();
    expect(topologyCalls().every((u) => !u.searchParams.has("hops"))).toBe(true);
  });
  // jsdom has no layout, so the stretch is read from the classes: the map column is a flex column,
  // the canvas grows to fill it, and its pane grows past the map's own height (a floor, not a fixed size),
  // which keeps the line key at the bottom beside a tall Filters panel at every level.
  it.each([
    ["namespaces", ""],
    ["groups", "&level=groups&namespace=shop"],
    ["focus", at(REF)],
  ])("stretches the %s map to the height of the Filters panel", async (level, search) => {
    answer = byLevel;
    draw(search);
    await waitFor(() => expect(document.querySelector("[data-canvas]")).toBeTruthy());
    expect(document.querySelector("[data-topology-level]")?.getAttribute("data-topology-level")).toBe(level);
    const column = document.querySelector("[data-level]") as HTMLElement;
    expect(column.className.split(" ")).toEqual(expect.arrayContaining(["flex", "flex-col"]));
    const canvas = column.querySelector("[data-canvas]") as HTMLElement;
    expect(canvas.parentElement).toBe(column);
    expect(canvas.className.split(" ")).toEqual(expect.arrayContaining(["flex", "flex-1", "flex-col"]));
    const pane = canvas.querySelector("[data-map-pane]") as HTMLElement;
    expect(pane.className.split(" ")).toContain("flex-1");
    expect(pane.style.height).toBe("");
    expect(pane.style.minHeight).toMatch(/^\d+px$/);
    // The line key follows the canvas, so the growing canvas pushes it to the bottom.
    expect(canvas.nextElementSibling?.hasAttribute("data-legend")).toBe(true);
  });
});

describe("map height", () => {
  const pane = () => document.querySelector("[data-map-pane]") as HTMLElement;
  /** A screen wide enough for the Filters panel beside the map. */
  function wide() {
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: q.includes("min-width: 768px"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
  }
  // The tallest a map gets, for jsdom's window: three quarters of its height, at most 720 px.
  const tallest = () => `${Math.min(720, Math.round(window.innerHeight * 0.75))}px`;
  // One namespace: a map far shorter than the window.
  const small = () => ({ body: answerOf({ level: "namespaces", cards: [ns("shop")], edges: [] }) });

  it("keeps a small map's pane at the window-based height on a wide screen, with the Filters panel open or folded", async () => {
    wide();
    answer = small;
    draw();
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(pane().style.minHeight).toBe(tallest());
    fireEvent.click(screen.getByRole("button", { name: "Collapse filters" }));
    await waitFor(() => expect(document.querySelector('[data-filters="closed"]')).toBeTruthy());
    expect(pane().style.minHeight).toBe(tallest());
  });

  it("scrolls a long Filters panel inside the row the map sets, never stretching the map past its floor", async () => {
    wide();
    answer = byLevel;
    draw(at(REF));
    await waitFor(() => expect(pane()).toBeTruthy());
    const panel = document.querySelector('[data-filters="open"]') as HTMLElement;
    const classes = (el: Element | null) => (el?.className ?? "").split(/\s+/);
    // jsdom lays nothing out, so the layout is read from the classes. Beside the map, the panel's
    // contents are taken out of the row's height and fill it, and only the list of kinds scrolls.
    expect(classes(panel)).toContain("relative");
    const frame = panel.querySelector("[data-filters-frame]");
    expect(frame?.parentElement).toBe(panel);
    expect(classes(frame)).toEqual(expect.arrayContaining(["flex", "flex-col", "md:absolute", "md:inset-0"]));
    const scroll = frame!.querySelector("[data-filters-scroll]");
    expect(classes(scroll)).toEqual(expect.arrayContaining(["md:min-h-0", "md:flex-1", "md:overflow-y-auto"]));
    expect(scroll!.querySelectorAll("[data-kind-row]").length).toBeGreaterThan(0);
    expect(frame!.querySelector('[aria-label="Collapse filters"]')?.closest("[data-filters-scroll]")).toBeNull();
    // Stacked above the map on a phone, the panel keeps its own height: nothing is taken out of the flow there.
    expect([...classes(frame), ...classes(scroll)].filter((c) => c === "absolute" || c.startsWith("overflow-") || c.startsWith("max-h"))).toEqual([]);
    // The map's own floor is unchanged by the panel.
    expect(pane().style.minHeight).toBe(tallest());
  });

  it("keeps the Filters panel at its own height beside a list or after Hide all, with every kind in reach", async () => {
    const classes = (el: Element | null) => (el?.className ?? "").split(/\s+/);
    const inFlow = () => {
      const panel = document.querySelector('[data-filters="open"]') as HTMLElement;
      expect(classes(panel)).toContain("md:min-h-80");
      const frame = panel.querySelector("[data-filters-frame]");
      const scroll = panel.querySelector("[data-filters-scroll]");
      expect(classes(frame)).not.toContain("md:absolute");
      expect(classes(scroll).filter((c) => c.includes("overflow") || c.includes("flex-1"))).toEqual([]);
      return panel;
    };
    wide();
    answer = byLevel;
    draw(`${at(REF)}&show=list`);
    await screen.findByRole("table");
    inFlow();
    cleanup();

    // An open app draws only its resources, so hiding every kind leaves no map.
    draw("&level=groups&namespace=shop&group=web");
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(classes(document.querySelector("[data-filters-frame]"))).toContain("md:absolute");
    fireEvent.click(screen.getByRole("button", { name: "Hide all" }));
    await waitFor(() => expect(document.querySelector("[data-none-shown]")).toBeTruthy());
    const panel = inFlow();
    // A single kind can be turned back on, and the map returns with the panel beside it again.
    fireEvent.click(within(panel).getByRole("button", { name: "Deployment" }));
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(classes(document.querySelector("[data-filters-frame]"))).toContain("md:absolute");
  });

  it("sizes the pane to the map on a narrow screen", async () => {
    phone(true);
    answer = small;
    draw("&show=map");
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(parseFloat(pane().style.minHeight)).toBeLessThan(parseFloat(tallest()));
  });
});

describe("links in from other namespaces", () => {
  const OTHER = "notread:shop/~other-namespaces";
  function inbound(): KubernetesTopologyView {
    return answerOf({
      level: "groups",
      namespace: "shop",
      cards: [
        app("shop", "web"),
        res("Ingress", "public", { namespace: "edge", external: true, health: "" }),
        { id: OTHER, type: "not_read", kind: "", namespace: "shop", name: "Other namespaces", reason: "namespace_not_readable", broken: 0 },
      ],
      edges: [line("res:Ingress/edge/public", "app:shop/web", "routes-to"), line(OTHER, "app:shop/web", "routes-to", { not_read: true, count: 4 })],
    });
  }

  it("draws a readable source as an outside card, and the unreadable ones as one faint card with its link count", async () => {
    answer = () => ({ body: inbound() });
    draw("&level=groups&namespace=shop");
    await screen.findByRole("button", { name: /^web .*, open app$/ });
    const other = card(OTHER);
    expect(other.textContent).toContain("Other namespaces (not readable)");
    expect(other.textContent).toContain("Links 4");
    expect(other.className).toContain("border-dashed");
    expect(other.className).toContain("opacity-70");
    expect(within(other).queryByRole("button")).toBeNull();
    const unread = document.querySelector(`[data-link="${OTHER}>app:shop/web"]`) as Element;
    expect(unread.getAttribute("data-tone")).toBe("muted");
    expect(unread.getAttribute("data-dash")).toBeTruthy();
    expect(unread.getAttribute("data-count")).toBe("4");
    const outside = screen.getByRole("button", { name: "public Outside Ingress · edge, focus" });
    expect(outside.textContent).toContain("Outside");
    expect(document.querySelector('[data-link="res:Ingress/edge/public>app:shop/web"]')?.getAttribute("data-kind")).toBe("traffic");
    expect([...document.querySelectorAll("[data-legend] [data-key]")].map((k) => k.getAttribute("data-key")).sort()).toEqual(["traffic", "unread"]);
    // A readable source opens in its own namespace.
    fireEvent.click(outside);
    await waitFor(() => expect([params().get("level"), params().get("ref"), params().get("namespace")]).toEqual(["focus", "Ingress/edge/public", "edge"]));
  });

  it("lists the unreadable sources as one row with its link count", async () => {
    answer = () => ({ body: inbound() });
    draw("&level=groups&namespace=shop&show=list");
    const table = await screen.findByRole("table");
    const row = within(table).getByText("Other namespaces (not readable)").closest("tr") as HTMLElement;
    expect(row.textContent).toContain("Links 4");
    expect(within(row).queryByRole("button")).toBeNull();
  });
});

describe("search", () => {
  it("finds a resource by name and opens the map on it, from the keyboard", async () => {
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    const box = screen.getByRole("combobox", { name: "Find a resource" });
    fireEvent.change(box, { target: { value: "bill" } });
    const list = await screen.findByRole("listbox", { name: "Resources found" });
    await waitFor(() => expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["billingDeployment · payments"]));
    expect(calls.some((u) => u.pathname === "/api/admin/kubernetes/topology/search" && u.searchParams.get("q") === "bill")).toBe(true);
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => expect(params().get("level")).toBe("focus"));
    expect([params().get("ref"), params().get("namespace")]).toEqual(["Deployment/payments/billing", "payments"]);
    await waitFor(() => expect(lastCall().searchParams.get("ref")).toBe("Deployment/payments/billing"));
  });

  it("sends one search for a burst of typing, once typing pauses, and none for a single character", async () => {
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    const searches = () => calls.filter((u) => u.pathname === "/api/admin/kubernetes/topology/search");
    const box = screen.getByRole("combobox", { name: "Find a resource" });
    // Only the typing runs on the test's clock; waiting for the answer uses the real one.
    vi.useFakeTimers();
    try {
      fireEvent.change(box, { target: { value: "b" } });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1_000);
      });
      expect(searches()).toHaveLength(0);
      for (const text of ["bi", "bil", "bill"]) {
        fireEvent.change(box, { target: { value: text } });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(100);
        });
      }
      expect(searches()).toHaveLength(0);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(250);
      });
      expect(searches().map((u) => u.searchParams.get("q"))).toEqual(["bill"]);
      // Let the answer arrive and render on the same clock, so no timer is left behind for the real one.
      for (let i = 0; i < 20 && !screen.queryByText("billing"); i++) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(10);
        });
      }
    } finally {
      vi.useRealTimers();
    }
    const list = screen.getByRole("listbox", { name: "Resources found" });
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["billingDeployment · payments"]);
    expect(searches()).toHaveLength(1);
  });

  it("moves through the matches with the arrows and closes them with Escape", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    const box = screen.getByRole("combobox", { name: "Find a resource" });
    fireEvent.change(box, { target: { value: "web" } });
    const list = await screen.findByRole("listbox", { name: "Resources found" });
    await waitFor(() => expect(within(list).getAllByRole("option")).toHaveLength(2));
    fireEvent.keyDown(box, { key: "ArrowDown" });
    expect(within(list).getAllByRole("option")[1].getAttribute("aria-selected")).toBe("true");
    expect(box.getAttribute("aria-activedescendant")).toBe(within(list).getAllByRole("option")[1].id);
    fireEvent.keyDown(box, { key: "Escape" });
    expect(screen.queryByRole("listbox")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});

describe("address", () => {
  it("reads every parameter from the address and walks back up by the breadcrumbs", async () => {
    answer = byLevel;
    draw(`&level=focus&namespace=shop&group=web&ref=${encodeURIComponent(REF)}`);
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(lastCall().searchParams.toString()).toBe(`level=focus&namespace=shop&ref=${encodeURIComponent(REF)}`);
    // Steps that share a name read apart by their level, on screen and to a screen reader.
    expect(crumbs()).toEqual(["Cluster", "Namespace shop", "App web", "Deployment web"]);
    const path = screen.getByRole("navigation", { name: "Topology path" });
    expect(path.querySelector("[aria-current=page]")?.textContent).toBe("Deployment web");
    expect([...path.querySelectorAll("[data-crumb-level]")].map((l) => l.textContent)).toEqual(["Namespace", "App", "Deployment"]);

    fireEvent.click(within(path).getByRole("button", { name: "App web" }));
    await waitFor(() => expect(params().get("level")).toBe("groups"));
    expect([params().get("namespace"), params().get("group"), params().get("ref")]).toEqual(["shop", "web", null]);
    await screen.findByRole("button", { name: /^web Deployment.*, focus$/ });

    fireEvent.click(within(screen.getByRole("navigation", { name: "Topology path" })).getByRole("button", { name: "Namespace shop" }));
    await waitFor(() => expect(params().get("group")).toBeNull());
    await screen.findByRole("button", { name: /^web .*, open app$/ });

    fireEvent.click(within(screen.getByRole("navigation", { name: "Topology path" })).getByRole("button", { name: "Cluster" }));
    await waitFor(() => expect(params().get("level")).toBe("namespaces"));
    expect(params().get("namespace")).toBeNull();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    expect(params().get("view")).toBe("topology");
  });

  it("steps back to a level it has the parameters for", async () => {
    answer = byLevel;
    draw("&level=groups");
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    expect(lastCall().searchParams.toString()).toBe("level=namespaces");
  });
});

describe("states", () => {
  it("says a focused resource deleted from the cluster is gone, with a way back", async () => {
    answer = (url) => (url.searchParams.get("level") === "focus" ? { status: 404, body: { error: "gone", code: "topology_resource_gone", retryable: false } } : byLevel(url));
    draw(at(REF));
    expect(await screen.findByText("No longer in this cluster")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Back to shop" }));
    await waitFor(() => expect(params().get("level")).toBe("groups"));
    await screen.findByRole("button", { name: /^web .*, open app$/ });
  });

  it("stops drawing a focused resource deleted while it is open", async () => {
    let gone = false;
    answer = (url) => (gone && url.searchParams.get("level") === "focus" ? { status: 404, body: { error: "gone", code: "topology_resource_gone", retryable: false } } : byLevel(url));
    const { client } = draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    gone = true;
    await act(async () => {
      await client.refetchQueries();
    });
    expect(await screen.findByText("No longer in this cluster")).toBeTruthy();
    expect(document.querySelector("[data-canvas]")).toBeNull();
    expect(screen.queryByRole("button", { name: /^web Deployment.*, details, warning$/ })).toBeNull();
    expect(document.querySelector("[data-refresh-failed]")).toBeNull();
  });

  it("says an app deleted from the cluster is gone too", async () => {
    answer = (url) => (url.searchParams.get("group") ? { status: 404, body: { error: "gone", code: "topology_resource_gone", retryable: false } } : byLevel(url));
    draw("&level=groups&namespace=shop&group=web");
    expect(await screen.findByText("No longer in this cluster")).toBeTruthy();
  });

  it("treats an answer without the focused resource as deleted too", async () => {
    answer = (url) => (url.searchParams.get("level") === "focus" ? { body: { ...focusView(), cards: focusView().cards.filter((c) => c.id !== HUB) } } : byLevel(url));
    draw(at(REF));
    expect(await screen.findByText("No longer in this cluster")).toBeTruthy();
  });

  it("says a namespace it cannot read is out of reach, with a way back", async () => {
    answer = (url) => (url.searchParams.get("level") === "groups" ? { status: 403, body: { error: "denied", code: "cluster_permission_denied", retryable: false } } : byLevel(url));
    draw("&level=groups&namespace=kube-system");
    expect(await screen.findByText("No access to kube-system")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Back to namespaces" }));
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
  });

  it("offers a namespace-only reader the namespaces it reads when none can be drawn", async () => {
    answer = () => ({ body: answerOf({ level: "namespaces", cards: [], edges: [], cluster_wide: false, readable_namespaces: ["payments", "shop"] }) });
    draw();
    fireEvent.click(await screen.findByRole("button", { name: "shop" }));
    await waitFor(() => expect([params().get("level"), params().get("namespace")]).toEqual(["groups", "shop"]));
  });

  it("reads namespace access only from the namespaces level", async () => {
    // A stray access list on another level is not offered as a way out.
    answer = () => ({ body: answerOf({ level: "groups", namespace: "shop", cards: [], edges: [], cluster_wide: false, readable_namespaces: ["payments"] }) });
    draw("&level=groups&namespace=shop");
    expect(await screen.findByText("No resources here")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "payments" })).toBeNull();
  });

  it("draws no warning line for links from other namespaces, and marks the unreadable kind only in the panel", async () => {
    answer = (url) =>
      url.searchParams.get("level") === "focus"
        ? { body: { ...focusView(), not_read: [{ kind: "Secret", reason: "forbidden" }, { kind: "~other-namespaces", reason: "history_store_timeout" }], sync: { ...sync, partial: true } } }
        : byLevel(url);
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(screen.queryByText("Links from other namespaces couldn't be read")).toBeNull();
    expect(document.querySelector("[data-inbound-unread]")).toBeNull();
    expect(document.querySelector('[data-kind-row="Secret"]')?.hasAttribute("data-no-access")).toBe(true);
    expect(screen.queryByText(/~other-namespaces/)).toBeNull();
  });

  it("names no kinds when the only entry is the failed inbound read", async () => {
    answer = (url) => (url.searchParams.get("level") === "focus" ? { body: { ...focusView(), not_read: [{ kind: "~other-namespaces", reason: "server_timeout" }], sync: { ...sync, partial: true } } } : byLevel(url));
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(screen.queryByText("Links from other namespaces couldn't be read")).toBeNull();
    expect(document.querySelectorAll("[data-no-access]")).toHaveLength(0);
  });

  it("says it is checking access while the inventory warms up, then draws the map", async () => {
    let warm = false;
    answer = (url) => (warm ? byLevel(url) : { status: 503, body: { error: "warming", code: "inventory_not_ready", retryable: true } });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      draw();
      expect(await screen.findByText("Checking access to stored data…")).toBeTruthy();
      expect(screen.queryByRole("alert")).toBeNull();
      warm = true;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });
      expect(await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ })).toBeTruthy();
    } finally {
      vi.useRealTimers();
    }
  });

  it("names the history database when the store fails, and retries on request", async () => {
    let healthy = false;
    answer = (url) => (healthy ? byLevel(url) : { status: 503, body: { error: "down", code: "history_store_unavailable", retryable: true } });
    draw();
    expect(await screen.findByText("The history database is not responding")).toBeTruthy();
    expect(screen.getByRole("alert").hasAttribute("data-store-fault")).toBe(true);
    healthy = true;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ })).toBeTruthy();
  });

  it("greys out the kinds not read in the panel, with no line about them or about kinds not installed", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(screen.queryByText(/Not read:/)).toBeNull();
    const secret = document.querySelector('[data-kind-row="Secret"]') as HTMLElement;
    expect(secret.textContent).toContain("no access");
    expect(within(secret).queryByRole("button")).toBeNull();
    expect(screen.queryByText(/Not installed/)).toBeNull();
    expect(document.querySelector("[data-absent-kinds]")).toBeNull();
  });
});

describe("phones", () => {
  it("opens in the List view under 640 px, and the details open as a bottom sheet", async () => {
    phone(true);
    answer = byLevel;
    draw(at(REF));
    const table = await screen.findByRole("table");
    expect(document.querySelector("[data-canvas]")).toBeNull();
    expect(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "List" }).getAttribute("aria-pressed")).toBe("true");
    const row = within(table).getAllByRole("button", { name: "web" })[0];
    expect(row.closest("tr")?.lastElementChild?.textContent).toBe("warning");
    // The name column takes only the width left over, so a long name truncates instead of pushing the last column off the card.
    expect(row.closest("td")?.className).toMatch(/(^| )w-full( |$)/);
    expect(row.closest("td")?.className).toMatch(/(^| )max-w-0( |$)/);
    expect(row.closest("tr")?.lastElementChild?.className).toContain("px-4");
    fireEvent.click(row);
    const dialog = await screen.findByRole("dialog", { name: "web, Deployment" });
    const sheet = dialog.closest("[data-drawer]") as HTMLElement;
    expect(sheet.className).toContain("inset-x-0");
    expect(sheet.className).toContain("bottom-0");
    fireEvent.click(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "Map" }));
    await waitFor(() => expect(params().get("show")).toBe("map"));
    await waitFor(() => expect(document.querySelector("[data-canvas]")).toBeTruthy());
  });
});

describe("stable layout", () => {
  it("keeps every card where it was across ten refreshes that reorder the answer", async () => {
    let round = 0;
    answer = () => {
      round++;
      const v = focusView();
      // Each refresh sends the cards and links in another order, with fresh health.
      const turn = <T,>(xs: T[]) => xs.map((_, i) => xs[(i + round) % xs.length]);
      return { body: { ...v, cards: turn(v.cards).map((c) => ({ ...c, health: round % 2 ? "warning" : "ok" })), edges: turn(v.edges).reverse() } };
    };
    const { client } = draw(`${at(REF)}&kinds=all`);
    await screen.findByRole("button", { name: /^web Deployment.*, details/ });
    // Every card but the one for the kind not read, which is never drawn.
    await waitFor(() => expect(Object.keys(positions())).toHaveLength(5));
    const first = positions();
    for (let i = 0; i < 10; i++) {
      const before = round;
      await act(async () => {
        await client.refetchQueries();
      });
      await waitFor(() => expect(round).toBe(before + 1));
      expect(positions()).toEqual(first);
    }
  });
});

describe("the Focus chain", () => {
  const DEP = "res:Deployment/shop/web";
  const RS_NEW = "res:ReplicaSet/shop/web-6f8c9d4b7";
  const RS_OLD = "res:ReplicaSet/shop/web-7d9f6c8b5";
  const OLDER = "older:Deployment/shop/web";
  const MORE = "more:Deployment/shop/web/Pod";
  const SHARED = "shared:shop";
  const pod = (rs: string, suffix: string, extra: Partial<KubernetesTopologyCard> = {}) => res("Pod", `${rs.split("/")[2]}-${suffix}`, { parent: rs, status: "Running", restarts: 0, ...extra });
  /** A Deployment mid-rollout: two live ReplicaSets with their Pods, older revisions, more Pods past the bound, and the config the cluster injects. */
  function chainView(pods: KubernetesTopologyCard[] = [pod(RS_NEW, "h5z9c", { status: "CrashLoopBackOff", restarts: 14, broken: 1, health: "critical" }), pod(RS_OLD, "x2k4p"), pod(RS_OLD, "m7r5t", { restarts: 1 })]): KubernetesTopologyView {
    return answerOf({
      level: "focus",
      namespace: "shop",
      ref: REF,
      cards: [
        res("Deployment", "web", { replicas: { ready: 2, desired: 3 } }),
        res("Service", "web"),
        res("ReplicaSet", "web-6f8c9d4b7", { parent: DEP, replicas: { ready: 0, desired: 1 } }),
        res("ReplicaSet", "web-7d9f6c8b5", { parent: DEP, replicas: { ready: 2, desired: 2 } }),
        ...pods,
        { id: OLDER, type: "older_revisions", kind: "ReplicaSet", namespace: "shop", name: "web", broken: 0, health: "ok", count: 8, parent: DEP },
        { id: MORE, type: "more", kind: "Pod", namespace: "shop", name: "web", broken: 0, health: "ok", count: 3, parent: DEP },
        { id: SHARED, type: "shared_config", kind: "", namespace: "shop", name: "Shared config", broken: 0, health: "ok", count: 3, counts: { ConfigMap: 2, Secret: 1 }, members: [{ kind: "ConfigMap", name: "istio-ca-root-cert", ref: "ConfigMap/shop/istio-ca-root-cert" }, { kind: "ConfigMap", name: "kube-root-ca.crt", ref: "ConfigMap/shop/kube-root-ca.crt" }, { kind: "Secret", name: "registry-pull", ref: "Secret/shop/registry-pull" }] },
      ],
      edges: [
        line("res:Service/shop/web", DEP, "exposes"),
        line(SHARED, DEP, "configures", { count: 42 }),
        line(DEP, RS_NEW, "owns"),
        line(DEP, RS_OLD, "owns"),
        line(DEP, OLDER, "owns"),
        line(DEP, MORE, "owns"),
        ...pods.flatMap((p) => [line(p.parent as string, p.id, "owns"), { ...line(DEP, p.id, "owns"), id: `${DEP}>${p.id}:owns:via`, via: p.parent }]),
      ],
    });
  }
  const panel = () => screen.getByRole("complementary", { name: "Topology filters" });
  const link = (from: string, to: string) => document.querySelector(`[data-link="${from}>${to}"]`);
  const podIds = () => [...document.querySelectorAll('[data-card^="res:Pod/"]')].map((c) => c.getAttribute("data-card")).sort();

  it("draws the Deployment straight to its Pods with ReplicaSet off, and through the ReplicaSets once it is on, with no new read", async () => {
    answer = () => ({ body: chainView() });
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment · 2\/3 ready.*, details/ });
    expect(podIds()).toEqual(["res:Pod/shop/web-6f8c9d4b7-h5z9c", "res:Pod/shop/web-7d9f6c8b5-m7r5t", "res:Pod/shop/web-7d9f6c8b5-x2k4p"]);
    expect(card(RS_OLD)).toBeNull();
    expect(card(OLDER)).toBeNull();
    expect(link(DEP, "res:Pod/shop/web-7d9f6c8b5-x2k4p")?.getAttribute("data-kind")).toBe("owns");
    const reads = topologyCalls().length;

    fireEvent.click(within(panel()).getByRole("button", { name: "ReplicaSet" }));
    expect(card(RS_OLD)).toBeTruthy();
    expect(card(OLDER)).toBeTruthy();
    expect(link(RS_OLD, "res:Pod/shop/web-7d9f6c8b5-x2k4p")).toBeTruthy();
    expect(link(DEP, RS_OLD)).toBeTruthy();
    expect(link(DEP, "res:Pod/shop/web-7d9f6c8b5-x2k4p")).toBeNull();
    // The panel counts the older revisions with the live ReplicaSets.
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("18 of 21 resources shown");

    fireEvent.click(within(panel()).getByRole("button", { name: "Pod" }));
    expect(podIds()).toEqual([]);
    expect(card(MORE)).toBeNull();
    expect(card(RS_OLD)).toBeTruthy();
    fireEvent.click(within(panel()).getByRole("button", { name: "ReplicaSet" }));
    expect(card(RS_OLD)).toBeNull();
    expect(document.querySelectorAll('[data-link*=">res:Pod/"]')).toHaveLength(0);
    expect(topologyCalls().length).toBe(reads);
  });

  it("reads each card in few words: replicas red when short, a Pod's state and restarts under the part of its name after the workload's", async () => {
    answer = () => ({ body: chainView() });
    draw(`${at(REF)}&kinds=${["Deployment", "ReplicaSet", "Pod", "Service", "ConfigMap"].join(",")}`);
    await screen.findByRole("button", { name: /^web Deployment · 2\/3 ready.*, details/ });
    expect(card(DEP).querySelector("[data-replicas-short]")?.textContent).toBe("2/3 ready");
    expect(card(DEP).querySelector("[data-replicas-short]")?.className).toContain("text-sev-critical-text");
    expect(card(RS_OLD).textContent).toContain("7d9f6c8b5");
    expect(card(RS_OLD).textContent).toContain("ReplicaSet · 2/2 ready");
    expect(card(RS_OLD).querySelector("[data-replicas-short]")).toBeNull();
    const x2k4p = card("res:Pod/shop/web-7d9f6c8b5-x2k4p");
    expect(x2k4p.textContent).toContain("7d9f6c8b5-x2k4p");
    expect(x2k4p.textContent).not.toContain("web-7d9f6c8b5-x2k4p");
    expect(x2k4p.getAttribute("title")).toBe("web-7d9f6c8b5-x2k4p");
    expect(x2k4p.textContent).toContain("Pod · Running · 0 restarts");
    expect(card("res:Pod/shop/web-7d9f6c8b5-m7r5t").textContent).toContain("Pod · Running · 1 restart");
    const broken = card("res:Pod/shop/web-6f8c9d4b7-h5z9c");
    expect(broken.textContent).toContain("Pod · CrashLoopBackOff · 14 restarts");
    expect(broken.querySelector("[data-problem]")).toBeTruthy();
    // The folded chain cards and the shared config are muted; older revisions open nothing.
    expect(card(OLDER).textContent).toContain("8 older revisions");
    expect(card(OLDER).textContent).toContain("ReplicaSet · 0 replicas");
    expect(card(OLDER).tagName).toBe("DIV");
    expect(card(MORE).textContent).toBe("+3 more Pods");
    expect(card(SHARED).textContent).toContain("Shared config (2)");
    // Its line counts the members the card shows, not the 42 links the server bundled.
    expect(document.querySelector(`[data-link="${SHARED}>${DEP}"]`)?.getAttribute("data-count")).toBe("2");
    expect(document.querySelector(`[data-link="${SHARED}>${DEP}"] [data-count-badge]`)?.textContent).toBe("2");
    for (const id of [OLDER, MORE, SHARED]) expect(card(id).className.split(" "), id).toContain("bg-surface");
    expect(card(DEP).className.split(" ")).not.toContain("bg-surface");
    // Owns lines add no key: the legend stays Traffic and Config.
    expect([...document.querySelectorAll("[data-legend] [data-key]")].map((k) => k.getAttribute("data-key")).sort()).toEqual(["config", "traffic"]);
    expect(document.querySelector("[data-map-hint]")?.textContent).toBe("Scroll to move, pinch or Ctrl + scroll to zoom");

    // The drawer holds the whole name, and the shared config's members of the shown kinds only (Secret is hidden).
    fireEvent.click(x2k4p);
    const dialog = await screen.findByRole("dialog", { name: "web-7d9f6c8b5-x2k4p, Pod" });
    expect(within(dialog).getByText("Restarts").nextElementSibling?.textContent).toBe("0");
    fireEvent.click(card(SHARED));
    const shared = await screen.findByRole("dialog", { name: "Shared config (2)" });
    expect([...shared.querySelectorAll("[data-members] li")].map((li) => li.textContent)).toEqual(["ConfigMap istio-ca-root-cert", "ConfigMap kube-root-ca.crt"]);
  });

  it("opens the Workloads list of the workload's own Pods from the +N more card, on the map and in the list", async () => {
    answer = () => ({ body: chainView() });
    const onOpenWorkloads = vi.fn();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <ToastCtx.Provider value={{ push: vi.fn() }}>
          <MemoryRouter initialEntries={[`/agent/kubernetes?view=topology${at(REF)}`]}>
            <Probe />
            <KubernetesTopologyPage onOpenWorkloads={onOpenWorkloads} />
          </MemoryRouter>
        </ToastCtx.Provider>
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "+3 more Pods, open in Workloads" }));
    expect(onOpenWorkloads).toHaveBeenCalledWith({ namespace: "shop", kind: "Pod", owner: "Deployment/web" });
    fireEvent.click(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "List" }));
    fireEvent.click(await within(await screen.findByRole("table")).findByRole("button", { name: "+3 more Pods" }));
    expect(onOpenWorkloads).toHaveBeenCalledTimes(2);
  });

  it("keeps every other card where it was, and the reader's view, when a refresh replaces one of three Pods", async () => {
    let pods = [pod(RS_OLD, "aaaaa"), pod(RS_OLD, "bbbbb"), pod(RS_OLD, "ccccc")];
    answer = () => ({ body: chainView(pods) });
    const { client } = draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details/ });
    await waitFor(() => expect(Object.keys(positions())).toContain("res:Pod/shop/web-7d9f6c8b5-bbbbb"));
    // The reader pans away from the opening view.
    fireEvent.click(screen.getByRole("button", { name: "Pan topology right" }));
    const viewport = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;
    const panned = viewport();
    const first = positions();
    pods = [pods[0], pod(RS_OLD, "ddddd"), pods[2]];
    await act(async () => {
      await client.refetchQueries();
    });
    await waitFor(() => expect(card("res:Pod/shop/web-7d9f6c8b5-ddddd")).toBeTruthy());
    const second = positions();
    expect(second["res:Pod/shop/web-7d9f6c8b5-ddddd"]).toBe(first["res:Pod/shop/web-7d9f6c8b5-bbbbb"]);
    for (const [id, at] of Object.entries(first)) if (id !== "res:Pod/shop/web-7d9f6c8b5-bbbbb") expect(second[id], id).toBe(at);
    expect(viewport()).toBe(panned);
  });

  it("keeps the card the drawer shows clear of it when a complete answer replaces a mid-sync one", async () => {
    // Mid-sync, three Pods are known and the reader opens the last; the complete answer brings three more.
    const target = "res:Pod/shop/web-7d9f6c8b5-p2";
    const first = [0, 1, 2].map((i) => pod(RS_OLD, `p${i}`));
    const all = [...first, ...[3, 4, 5].map((i) => pod(RS_OLD, `p${i}`))];
    let complete = false;
    answer = () => ({ body: complete ? chainView(all) : { ...chainView(first), sync: { state: "syncing", age_s: 0, partial: true } } });
    const { client } = draw(at(REF));
    fireEvent.click(await screen.findByRole("button", { name: /^7d9f6c8b5-p2 Pod.*, details/ }));
    await screen.findByRole("dialog", { name: "web-7d9f6c8b5-p2, Pod" });
    complete = true;
    await act(async () => {
      await client.refetchQueries();
    });
    await waitFor(() => expect(card("res:Pod/shop/web-7d9f6c8b5-p5")).toBeTruthy());
    // jsdom lays nothing out: the pane is the map's fallback width, and the drawer covers its right side.
    const nums = (t: string) => (t.match(/-?\d+(\.\d+)?/g) ?? []).map(Number);
    const [vx, vy, zoom] = nums((document.querySelector(".react-flow__viewport") as HTMLElement).style.transform);
    const [x, y] = nums((document.querySelector(`.react-flow__node[data-id="${target}"]`) as HTMLElement).style.transform);
    const left = vx + x * zoom;
    expect(left).toBeGreaterThanOrEqual(0);
    expect(left + 288 * zoom).toBeLessThanOrEqual(960 - DRAWER_WIDTH);
    expect(vy + y * zoom).toBeGreaterThanOrEqual(0);
    expect(screen.getByRole("dialog", { name: "web-7d9f6c8b5-p2, Pod" })).toBeTruthy();
  });

  it("stands many Pods in a framed grid with one line to the frame", async () => {
    const many = Array.from({ length: 12 }, (_, i) => pod(RS_OLD, `p${String(i).padStart(3, "0")}`));
    answer = () => ({ body: chainView(many) });
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details/ });
    const frame = document.querySelector('[data-frame^="frame:"]') as HTMLElement;
    expect(frame.textContent).toBe("Pods");
    expect(document.querySelectorAll('[data-link*=">res:Pod/"]')).toHaveLength(0);
    expect(document.querySelectorAll('[data-card^="res:Pod/"]')).toHaveLength(12);
  });
});

describe("cards with nothing to open", () => {
  const daemonApp = () => app("shop", "log-shipper", { counts: { DaemonSet: 1, Pod: 6 } });

  it("opens an app or namespace holding a bare Pod beside a hidden DaemonSet, and not one with the DaemonSet alone, by the server's next-level counts", async () => {
    const mixed = app("shop", "agent", { counts: { DaemonSet: 1, Pod: 34 }, unit_counts: { DaemonSet: 1, Pod: 1 } });
    const alone = app("shop", "log-shipper", { counts: { DaemonSet: 1, Pod: 6 }, unit_counts: { DaemonSet: 1 } });
    answer = (url) =>
      url.searchParams.get("level") === "groups"
        ? { body: answerOf({ level: "groups", namespace: "shop", cards: [mixed, alone], edges: [] }) }
        : { body: answerOf({ level: "namespaces", cluster_wide: true, cards: [ns("shop", { counts: { DaemonSet: 2, Pod: 40 }, unit_counts: { DaemonSet: 2, Pod: 1 } }), ns("logging", { counts: { DaemonSet: 1, Pod: 6 }, unit_counts: { DaemonSet: 1 } })], edges: [] }) };
    draw();
    await screen.findByRole("button", { name: /^shop .*, open namespace$/ });
    expect(card("ns:logging").getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: /^shop .*, open namespace$/ }));
    const open = await screen.findByRole("button", { name: /^agent .*, open app$/ });
    expect(card("app:shop/log-shipper").getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(open);
    await waitFor(() => expect(params().get("group")).toBe("agent"));
  });

  it("fits the map once more when a mid-sync answer gives way to a complete one, unless the reader moved it", async () => {
    const few = () => answerOf({ level: "namespaces", cluster_wide: true, cards: [ns("shop")], edges: [], sync: { state: "syncing", age_s: 0, partial: true } });
    const all = () => answerOf({ level: "namespaces", cluster_wide: true, cards: ["a", "b", "c", "d", "e", "f", "g", "h", "shop"].map((n) => ns(n)), edges: [] });
    const viewport = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;
    for (const pan of [false, true]) {
      let complete = false;
      answer = () => ({ body: complete ? all() : few() });
      const { client, unmount } = draw();
      await screen.findByRole("button", { name: /^shop .*, open namespace$/ });
      if (pan) fireEvent.click(screen.getByRole("button", { name: "Pan topology right" }));
      const before = viewport();
      complete = true;
      await act(async () => {
        await client.refetchQueries();
      });
      await waitFor(() => expect(card("ns:h")).toBeTruthy());
      if (pan) expect(viewport(), "moved by the reader").toBe(before);
      else await waitFor(() => expect(viewport(), "refit").not.toBe(before));
      // A later complete answer for the same place keeps the view.
      const settledView = viewport();
      await act(async () => {
        await client.refetchQueries();
      });
      expect(viewport()).toBe(settledView);
      unmount();
    }
  });

  it("draws an app whose only workload kind is hidden greyed, not a button, with no click or Enter, and opens it once that kind is shown", async () => {
    answer = (url) => (url.searchParams.get("level") === "groups" && !url.searchParams.get("group") ? { body: answerOf({ level: "groups", namespace: "shop", cards: [app("shop", "web"), daemonApp()], edges: [] }) } : byLevel(url));
    draw("&level=groups&namespace=shop");
    await screen.findByRole("button", { name: /^web .*, open app$/ });
    const shipper = card("app:shop/log-shipper");
    expect(shipper.tagName).toBe("DIV");
    expect(shipper.getAttribute("aria-disabled")).toBe("true");
    expect(shipper.hasAttribute("tabindex")).toBe(false);
    expect(shipper.getAttribute("aria-label")).toBeNull();
    expect(shipper.className).toContain("opacity-60");
    // The shown Pods are still counted on it, with no extra words.
    expect(shipper.textContent).toBe("log-shipper Pod\u00a06");
    fireEvent.click(shipper);
    fireEvent.keyDown(shipper, { key: "Enter" });
    expect(params().get("group")).toBeNull();
    expect(screen.queryByRole("button", { name: /^log-shipper/ })).toBeNull();

    fireEvent.click(within(screen.getByRole("complementary", { name: "Topology filters" })).getByRole("button", { name: "DaemonSet" }));
    const open = await screen.findByRole("button", { name: /^log-shipper .*, open app$/ });
    expect(open.hasAttribute("aria-disabled")).toBe(false);
    fireEvent.click(open);
    await waitFor(() => expect(params().get("group")).toBe("log-shipper"));
  });

  it("disables a namespace whose apps would all be disabled, on the map and in the list", async () => {
    answer = () => ({ body: answerOf({ level: "namespaces", cluster_wide: true, cards: [ns("shop"), ns("amazon-guardduty", { counts: { DaemonSet: 1, Pod: 33 } })], edges: [] }) });
    draw();
    await screen.findByRole("button", { name: /^shop .*, open namespace$/ });
    expect(card("ns:amazon-guardduty").getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByRole("button", { name: /^amazon-guardduty/ })).toBeNull();
    fireEvent.click(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "List" }));
    const table = await screen.findByRole("table");
    expect(within(table).getByRole("button", { name: "shop" })).toBeTruthy();
    expect(within(table).queryByRole("button", { name: "amazon-guardduty" })).toBeNull();
    // The list greys the row as the map greys the card, with no extra words, and the row opens nothing.
    const row = within(table).getByText("amazon-guardduty").closest("tr") as HTMLElement;
    expect(row.getAttribute("aria-disabled")).toBe("true");
    expect(row.className.split(" ")).toContain("opacity-60");
    expect(row.className).not.toContain("cursor-pointer");
    expect(row.querySelector("button, [tabindex]")).toBeNull();
    fireEvent.click(row);
    expect(params().get("level")).toBeNull();
    const open = within(table).getByRole("button", { name: "shop" }).closest("tr") as HTMLElement;
    expect(open.hasAttribute("aria-disabled")).toBe(false);
    expect(open.className.split(" ")).not.toContain("opacity-60");
  });

  it("greys an app with nothing to open in a phone's List view, and opens it once its kind is shown", async () => {
    phone(true);
    answer = (url) => (url.searchParams.get("level") === "groups" && !url.searchParams.get("group") ? { body: answerOf({ level: "groups", namespace: "shop", cards: [app("shop", "web"), daemonApp()], edges: [] }) } : byLevel(url));
    draw("&level=groups&namespace=shop");
    const table = await screen.findByRole("table");
    await within(table).findByRole("button", { name: "web" });
    const shipper = within(table).getByText("log-shipper").closest("tr") as HTMLElement;
    expect(shipper.getAttribute("aria-disabled")).toBe("true");
    expect(shipper.className.split(" ")).toContain("opacity-60");
    expect(within(shipper).queryByRole("button")).toBeNull();
    fireEvent.click(shipper);
    expect(params().get("group")).toBeNull();
    fireEvent.click(within(screen.getByRole("complementary", { name: "Topology filters" })).getByRole("button", { name: "Expand filters" }));
    fireEvent.click(within(screen.getByRole("complementary", { name: "Topology filters" })).getByRole("button", { name: "DaemonSet" }));
    fireEvent.click(await within(screen.getByRole("table")).findByRole("button", { name: "log-shipper" }));
    await waitFor(() => expect(params().get("group")).toBe("log-shipper"));
  });
});

describe("moving the map", () => {
  const pane = () => document.querySelector(".react-flow__pane") as HTMLElement;
  const viewport = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;

  it("moves the Topology map on the wheel, keeps the wheel from the page, and does not drag it with a mouse or trackpad", async () => {
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^shop .*, open namespace/ });
    expect(pane().classList.contains("draggable")).toBe(false);
    const before = viewport();
    const ev = new WheelEvent("wheel", { bubbles: true, cancelable: true, deltaY: 120 });
    act(() => {
      pane().dispatchEvent(ev);
    });
    expect(ev.defaultPrevented).toBe(true);
    await waitFor(() => expect(viewport()).not.toBe(before));
  });

  it("still drags the Topology map on a touch screen", async () => {
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: q.includes("pointer: coarse"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^shop .*, open namespace/ });
    expect(pane().classList.contains("draggable")).toBe(true);
  });
});

describe("loading", () => {
  it("loads the page on first open, apart from the tab's own code", async () => {
    answer = byLevel;
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <ToastCtx.Provider value={{ push: vi.fn() }}>
          <MemoryRouter initialEntries={["/agent/kubernetes?view=topology"]}>
            <KubernetesTopology />
          </MemoryRouter>
        </ToastCtx.Provider>
      </QueryClientProvider>,
    );
    expect(await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ })).toBeTruthy();
  });
});

/** Every word a card shows, in order, as axe reads them for "label in name". */
const words = (text: string) => text.toLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim().split(/\s+/).filter(Boolean);
function nameHoldsVisibleText(button: HTMLElement): boolean {
  const name = words(button.getAttribute("aria-label") ?? "");
  const texts: string[] = [];
  const walker = document.createTreeWalker(button, NodeFilter.SHOW_TEXT);
  for (let n = walker.nextNode(); n; n = walker.nextNode()) texts.push(n.textContent ?? "");
  const shown = words(texts.join(" "));
  return name.some((_, i) => shown.every((w, j) => name[i + j] === w));
}

describe("live refresh", () => {
  it("refreshes the open map when the cluster commits a change, into the gone state", async () => {
    let gone = false;
    answer = (url) => (gone && url.searchParams.get("level") === "focus" ? { status: 404, body: { error: "gone", code: "topology_resource_gone", retryable: false } } : byLevel(url));
    let emit: ((event: { event: string; id?: string; data: string }) => void) | undefined;
    vi.spyOn(api, "kubernetesCommitStream").mockImplementation((onEvent, signal) => new Promise<void>((resolve) => {
      emit = onEvent;
      signal?.addEventListener("abort", () => resolve(), { once: true });
    }));
    draw(at(REF), vi.fn(), true);
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    await waitFor(() => expect(emit).toBeDefined());
    const before = topologyCalls().length;
    gone = true;
    act(() => emit?.({ event: "committed", id: "7", data: JSON.stringify({ revision: 7, evidence_sequence: 7, kinds: ["Deployment"], cluster_id: "east" }) }));
    expect(await screen.findByText("No longer in this cluster")).toBeTruthy();
    expect(topologyCalls().length).toBe(before + 1);
    expect(document.querySelector("[data-canvas]")).toBeNull();
  });
});

describe("filters", () => {
  const panel = () => screen.getByRole("complementary", { name: "Topology filters" });
  const row = (kind: string) => document.querySelector(`[data-kind-row="${kind}"]`) as HTMLElement;
  const shownKinds = () => [...document.querySelectorAll("[data-kind-row][data-shown=true]")].map((r) => r.getAttribute("data-kind-row"));

  it("opens with the default kinds shown, each counted for the view, and draws only those", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(within(panel()).getByText("Filters")).toBeTruthy();
    expect(shownKinds()).toEqual(["Ingress", "HTTPRoute", "Gateway", "Service", "Deployment", "Pod"]);
    expect([...panel().querySelectorAll("summary")].map((x) => x.textContent)).toEqual(["Networking", "Workloads", "Configuration"]);
    // Counts are for this focus: the Deployment folds a ReplicaSet and three Pods; the outside Service is not counted.
    expect(row("Pod").textContent).toBe("Pod3");
    expect(row("ReplicaSet").textContent).toContain("1");
    expect(row("Gateway").textContent).toContain("0");
    expect(within(row("HorizontalPodAutoscaler")).getByRole("button", { name: "HorizontalPodAutoscaler" }).getAttribute("aria-pressed")).toBe("false");
    expect(card("res:HorizontalPodAutoscaler/shop/web")).toBeNull();
    expect(card("res:Ingress/shop/public")).toBeTruthy();
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("6 of 8 resources shown");
    expect(within(panel()).getByRole("button", { name: "Show all" }).getAttribute("aria-pressed")).toBe("false");
  });

  it("hides and shows cards on a toggle at once, with no new read", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    const reads = topologyCalls().length;
    fireEvent.click(within(panel()).getByRole("button", { name: "HorizontalPodAutoscaler" }));
    expect(card("res:HorizontalPodAutoscaler/shop/web")).toBeTruthy();
    expect(within(panel()).getByRole("button", { name: "HorizontalPodAutoscaler" }).getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(within(panel()).getByRole("button", { name: "Ingress" }));
    expect(card("res:Ingress/shop/public")).toBeNull();
    expect(document.querySelector('[data-link="res:Ingress/shop/public>res:Service/shop/web"]')).toBeNull();
    // Focus's own resource stays, whatever its kind.
    fireEvent.click(within(panel()).getByRole("button", { name: "Deployment" }));
    expect(card(HUB)).toBeTruthy();
    expect(topologyCalls().length).toBe(reads);
    expect(params().get("kinds")?.split(",").sort()).toEqual(["Gateway", "HTTPRoute", "HorizontalPodAutoscaler", "Pod", "Service"]);
  });

  it("shows every kind with Show all and none with Hide all, keeping namespace and app cards faint", async () => {
    answer = byLevel;
    draw("&level=groups&namespace=shop");
    await screen.findByRole("button", { name: /^web .*, open app$/ });
    expect(card("app:shop/~unattached").hasAttribute("data-dimmed")).toBe(true);
    expect(card("app:shop/~unattached").textContent).toContain("No shown kinds");
    fireEvent.click(within(panel()).getByRole("button", { name: "Show all" }));
    expect(within(panel()).getByRole("button", { name: "Show all" }).getAttribute("aria-pressed")).toBe("true");
    expect(card("app:shop/~unattached").hasAttribute("data-dimmed")).toBe(false);
    expect(card("app:shop/~unattached").textContent).toContain("ConfigMap\u00a02");
    expect(params().get("kinds")).toBe("all");
    fireEvent.click(within(panel()).getByRole("button", { name: "Hide all" }));
    expect(within(panel()).getByRole("button", { name: "Hide all" }).getAttribute("aria-pressed")).toBe("true");
    expect(shownKinds()).toEqual([]);
    expect(card("res:Ingress/shop/public")).toBeNull();
    expect(card("app:shop/web").hasAttribute("data-dimmed")).toBe(true);
    // Nothing to open under no kinds: the card is greyed and is no button.
    expect(card("app:shop/web").tagName).toBe("DIV");
    expect(card("app:shop/web").getAttribute("aria-disabled")).toBe("true");
    expect(card("app:shop/web").textContent).toContain("No shown kinds");
    expect(screen.queryByRole("button", { name: /^web .*, open app$/ })).toBeNull();
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("3 apps, 0 of 12 resources shown");
  });

  it("collapses the panel and opens it again", async () => {
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    const collapse = within(panel()).getByRole("button", { name: "Collapse filters" });
    expect(collapse.getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(collapse);
    expect(document.querySelector("[data-kind-row]")).toBeNull();
    const expand = within(panel()).getByRole("button", { name: "Expand filters" });
    expect(expand.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(expand);
    expect(row("Pod")).toBeTruthy();
  });

  it("starts folded on a phone", async () => {
    phone(true);
    answer = byLevel;
    draw();
    await screen.findByRole("table");
    expect(within(panel()).getByRole("button", { name: "Expand filters" })).toBeTruthy();
  });

  it("lists a kind it cannot read greyed with no access and no toggle, from the server's list and counts", async () => {
    const v = namespacesView();
    // The cards hold what the server counts: the NetworkPolicies are in edge.
    const cards = v.cards.map((c) => (c.id === "ns:edge" ? { ...c, counts: { ...c.counts, NetworkPolicy: 2 } } : c));
    answer = () => ({ body: answerOf({ ...v, cards, kind_counts: { Pod: 12, Deployment: 6, NetworkPolicy: 2 }, not_read_kinds: ["Secret"] }) });
    draw();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    expect(row("Secret").textContent).toContain("no access");
    expect(within(row("Secret")).queryByRole("button")).toBeNull();
    expect(row("Pod").textContent).toContain("12");
    // A kind outside the three groups is listed under Other.
    expect([...panel().querySelectorAll("summary")].map((x) => x.textContent)).toEqual(["Networking", "Workloads", "Configuration", "Other"]);
    expect(row("NetworkPolicy").textContent).toContain("2");
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("3 namespaces, 18 of 20 resources shown");
    expect(screen.queryByText(/Not read/)).toBeNull();
    fireEvent.click(within(panel()).getByRole("button", { name: "Show all" }));
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("3 namespaces, 20 of 20 resources shown");
  });

  it("keeps the choice in the address while moving between levels, and stores nothing in the browser", async () => {
    answer = byLevel;
    const stored = vi.spyOn(Storage.prototype, "setItem");
    const first = draw();
    fireEvent.click(within(await screen.findByRole("complementary", { name: "Topology filters" })).getByRole("button", { name: "ConfigMap" }));
    fireEvent.click(screen.getByRole("button", { name: /^shop.*, open namespace/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^web .*, open app$/ }));
    await screen.findByRole("button", { name: /^web Deployment.*, focus$/ });
    expect(card("res:ConfigMap/shop/web-config")).toBeTruthy();
    expect(row("ConfigMap").getAttribute("data-shown")).toBe("true");
    expect(params().get("kinds")).toContain("ConfigMap");
    expect(stored).not.toHaveBeenCalled();
    first.unmount();
    // A visit with no choice in the address gets the defaults.
    draw("&level=groups&namespace=shop&group=web");
    await screen.findByRole("button", { name: /^web Deployment.*, focus$/ });
    expect(card("res:ConfigMap/shop/web-config")).toBeNull();
    expect(shownKinds()).toEqual(["Ingress", "HTTPRoute", "Gateway", "Service", "Deployment", "Pod"]);
  });

  it("falls back to the defaults for an address whose kinds are all invalid", async () => {
    answer = byLevel;
    draw(`${at(REF)}&kinds=%3Cbad%3E,1x`);
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(shownKinds()).toEqual(["Ingress", "HTTPRoute", "Gateway", "Service", "Deployment", "Pod"]);
  });

  it("counts only the resources inside drawn cards: folded Pods go with a hidden Deployment", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    fireEvent.click(within(panel()).getByRole("button", { name: "Show all" }));
    // Focus's Deployment stays drawn whatever its kind, so focus on the Ingress to hide a Deployment for real.
    fireEvent.click(screen.getByRole("button", { name: "public Ingress, details" }));
    fireEvent.click(within(await screen.findByRole("dialog", { name: "public, Ingress" })).getByRole("button", { name: "Focus here" }));
    await waitFor(() => expect(params().get("ref")).toBe("Ingress/shop/public"));
    await screen.findByRole("button", { name: /^public Ingress.*, details/ });
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("8 of 8 resources shown");
    fireEvent.click(within(panel()).getByRole("button", { name: "Deployment" }));
    expect(card(HUB)).toBeNull();
    // The Deployment, its ReplicaSet and its three Pods are no longer drawn, though Pod and ReplicaSet are shown.
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("3 of 8 resources shown");
    // The panel's rows add up to the total.
    const rows = [...document.querySelectorAll("[data-kind-row]:not([data-no-access])")].map((r) => Number(r.querySelector("[data-kind-count]")?.textContent ?? "0"));
    expect(rows.reduce((a, b) => a + b, 0)).toBe(8);
  });

  it("never draws a card or a line for a kind not read, even with Show all", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details, warning$/ });
    expect(card("notread:shop/Secret")).toBeNull();
    expect(document.querySelector(`[data-link="${HUB}>notread:shop/Secret"]`)).toBeNull();
    fireEvent.click(within(panel()).getByRole("button", { name: "Show all" }));
    expect(within(panel()).getByRole("button", { name: "Show all" }).getAttribute("aria-pressed")).toBe("true");
    expect(card("notread:shop/Secret")).toBeNull();
    expect(document.querySelector(`[data-link="${HUB}>notread:shop/Secret"]`)).toBeNull();
    expect(document.querySelectorAll('[data-type="not_read"]')).toHaveLength(0);
  });

  it("keeps keyboard focus on the panel's toggle when it collapses and expands", async () => {
    answer = byLevel;
    draw();
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    const collapse = within(panel()).getByRole("button", { name: "Collapse filters" });
    collapse.focus();
    fireEvent.click(collapse);
    await waitFor(() => expect(document.activeElement?.getAttribute("aria-label")).toBe("Expand filters"));
    fireEvent.click(document.activeElement as HTMLElement);
    await waitFor(() => expect(document.activeElement?.getAttribute("aria-label")).toBe("Collapse filters"));
  });

  it("does not filter the view again on a re-render with the same kinds", async () => {
    answer = byLevel;
    draw("&kinds=Pod,Deployment");
    await screen.findByRole("button", { name: /^payments\b.*, open namespace$/ });
    const spy = vi.mocked(kindFilter.filterView);
    const before = spy.mock.calls.length;
    // Folding the panel re-renders the page with the same address.
    fireEvent.click(within(panel()).getByRole("button", { name: "Collapse filters" }));
    fireEvent.click(within(panel()).getByRole("button", { name: "Expand filters" }));
    expect(spy.mock.calls.length).toBe(before);
  });

  it("draws a crowded view whole, with no too-many box and no not-read line", async () => {
    const apps = Array.from({ length: 400 }, (_, i) => app("reports", `report-${String(i).padStart(3, "0")}`, { broken: i === 7 ? 1 : 0, health: i === 7 ? "critical" : "ok" }));
    answer = () => ({ body: answerOf({ level: "groups", namespace: "reports", cards: apps, edges: [], not_read: [{ kind: "Secret", reason: "forbidden" }] }) });
    draw("&level=groups&namespace=reports");
    await waitFor(() => expect(document.querySelector("[data-canvas]")).toBeTruthy());
    expect(document.querySelector("[data-too-many]")).toBeNull();
    expect(screen.queryByText(/too many/i)).toBeNull();
    expect(screen.queryByText(/Not read/)).toBeNull();
    expect(document.querySelector("[data-shown-count]")?.textContent).toBe("400 apps, 1,600 of 1,600 resources shown");
    // The map opens fitted, so this many apps draw as tiles; a broken one keeps its name.
    await waitFor(() => expect(document.querySelectorAll("[data-tile]").length).toBeGreaterThan(0));
    const broken = document.querySelector('[data-card="app:reports/report-007"]') as HTMLElement;
    expect(broken.hasAttribute("data-tile-broken")).toBe(true);
    expect(broken.querySelector("[data-tile-name]")?.textContent).toBe("report-007");
    expect(broken.getAttribute("aria-label")).toMatch(/^report-007 .*, open app, critical$/);
    for (const name of ["Pan topology left", "Pan topology up", "Pan topology down", "Pan topology right"]) expect(screen.getByRole("button", { name })).toBeTruthy();
    expect(document.querySelector("[data-zoom-percent]")?.textContent).toMatch(/^\d+%$/);
  });

  it("draws zoomed-out tiles faint, as cards are, when Hide all leaves them no shown kinds", async () => {
    const apps = Array.from({ length: 400 }, (_, i) => app("reports", `report-${String(i).padStart(3, "0")}`));
    answer = () => ({ body: answerOf({ level: "groups", namespace: "reports", cards: apps, edges: [] }) });
    draw("&level=groups&namespace=reports");
    await waitFor(() => expect(document.querySelectorAll("[data-tile]").length).toBeGreaterThan(0));
    expect(document.querySelectorAll("[data-tile][data-dimmed]").length).toBe(0);
    fireEvent.click(within(panel()).getByRole("button", { name: "Hide all" }));
    await waitFor(() => expect(document.querySelector("[data-shown-count]")?.textContent).toBe("400 apps, 0 of 1,600 resources shown"));
    const tiles = [...document.querySelectorAll<HTMLElement>("[data-tile]")];
    expect(tiles.length).toBeGreaterThan(0);
    for (const tile of tiles) {
      expect(tile.hasAttribute("data-dimmed")).toBe(true);
      expect(tile.className).toContain("opacity-60");
    }
    expect(tiles[0].tagName).toBe("DIV");
    expect(tiles[0].getAttribute("aria-disabled")).toBe("true");
  });

  it("draws a 2,000-card view", async () => {
    const apps = Array.from({ length: 2000 }, (_, i) => app("big", `app-${String(i).padStart(4, "0")}`));
    const entries = Array.from({ length: 20 }, (_, i) => res("Ingress", `in-${i}`, { namespace: "big" }));
    const edges = entries.map((e, i) => line(e.id, apps[i * 50].id, "routes-to"));
    answer = () => ({ body: answerOf({ level: "groups", namespace: "big", cards: [...entries, ...apps], edges }) });
    draw("&level=groups&namespace=big");
    await waitFor(() => expect(document.querySelector("[data-shown-count]")?.textContent).toBe("2,000 apps, 8,020 of 8,020 resources shown"));
    await waitFor(() => expect(document.querySelectorAll(".react-flow__node").length).toBeGreaterThan(0));
    expect(document.querySelector("[data-canvas]")).toBeTruthy();
  });

  it("says in one line, in the level's unit, when the server sent only the most relevant part of the view", async () => {
    answer = (url) => {
      const level = url.searchParams.get("level");
      const v = level === "groups" ? groupsView(url.searchParams.get("group") ?? undefined) : level === "focus" ? focusView() : namespacesView();
      return { body: { ...v, truncated: { shown: 5000, total: 7342 } } };
    };
    for (const [search, unit] of [["", "namespaces"], ["&level=groups&namespace=shop", "apps"], ["&level=groups&namespace=shop&group=web", "resources"], [at(REF), "resources"]] as const) {
      const { unmount } = draw(search);
      await waitFor(() => expect(document.querySelector("[data-card]")).toBeTruthy());
      expect(document.querySelector("[data-shown-count]")?.textContent, search).toBe(`Showing 5,000 of 7,342 ${unit}`);
      expect(screen.getAllByText(/Showing 5,000 of 7,342/)).toHaveLength(1);
      expect(screen.queryByText(/resources shown/)).toBeNull();
      expect(screen.queryByRole("alert")).toBeNull();
      unmount();
    }
  });
});

describe("history", () => {
  it("steps Back and Forward through levels, while a kind toggle and the selection replace their entry", async () => {
    answer = byLevel;
    draw();
    fireEvent.click(await screen.findByRole("button", { name: /^shop.*, open namespace/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^web .*, open app$/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^web Deployment.*, focus$/ }));
    await screen.findByRole("button", { name: /^web Deployment.*, details/ });
    fireEvent.click(within(screen.getByRole("complementary", { name: "Topology filters" })).getByRole("button", { name: "ConfigMap" }));
    await waitFor(() => expect(params().get("kinds")).toContain("ConfigMap"));
    fireEvent.click(await screen.findByRole("button", { name: /^web Deployment.*, details/ }));
    await waitFor(() => expect(params().get("sel")).toBeTruthy());

    act(() => go(-1));
    await waitFor(() => expect([params().get("level"), params().get("group"), params().get("ref")]).toEqual(["groups", "web", null]));
    act(() => go(-1));
    await waitFor(() => expect([params().get("level"), params().get("group")]).toEqual(["groups", null]));
    act(() => go(-1));
    await waitFor(() => expect(params().get("level")).toBeNull());
    expect(params().get("view")).toBe("topology");
    act(() => go(-1));
    await waitFor(() => expect(params().get("view")).toBeNull());
    act(() => go(2));
    await waitFor(() => expect([params().get("level"), params().get("namespace")]).toEqual(["groups", "shop"]));
    await screen.findByRole("button", { name: /^web .*, open app$/ });
  });
});

describe("accessible cards", () => {
  it("names every card button by its visible words first, then what it does", async () => {
    answer = byLevel;
    for (const search of ["", "&level=groups&namespace=shop", at(REF)]) {
      const { unmount } = draw(search);
      await waitFor(() => expect(document.querySelectorAll("[data-card]").length).toBeGreaterThan(0));
      await waitFor(() => expect(document.querySelectorAll("button[data-card]").length).toBeGreaterThan(0));
      for (const b of document.querySelectorAll<HTMLElement>("button[data-card]")) expect(nameHoldsVisibleText(b), `${b.getAttribute("aria-label")} / ${b.textContent}`).toBe(true);
      unmount();
    }
    draw();
    expect(await screen.findByRole("button", { name: "shop Pod 4 · Deployment 2 2 broken, open namespace, critical" })).toBeTruthy();
  });

  it("writes the drawer's health word in body text with a coloured dot, for ok, warning and critical, in both themes", async () => {
    for (const theme of ["dark", "light"]) {
      document.documentElement.setAttribute("data-theme", theme);
      try {
        for (const [health, dot] of [["ok", null], ["warning", "warn"], ["critical", "critical"]] as const) {
          answer = (url) => (url.searchParams.get("level") === "focus" ? { body: { ...focusView(), cards: focusView().cards.map((c) => (c.id === HUB ? { ...c, health, collapsed: undefined } : c)) } } : byLevel(url));
          const { unmount } = draw(at(REF));
          const hub = await screen.findByRole("button", { name: new RegExp(`^web Deployment.*, details`) });
          fireEvent.click(hub);
          const dialog = await screen.findByRole("dialog", { name: "web, Deployment" });
          const value = dialog.querySelector(`[data-health="${health}"]`) as HTMLElement;
          expect(value.className, `${theme} ${health}`).toContain("text-ink-100");
          expect(value.className, `${theme} ${health}`).not.toMatch(/text-sev-/);
          expect(value.querySelector("[data-health-dot]")?.getAttribute("data-health-dot") ?? null, `${theme} ${health}`).toBe(dot);
          unmount();
        }
      } finally {
        document.documentElement.removeAttribute("data-theme");
      }
    }
  });

  it("draws no secondary text in the low-contrast shade, on the map, the switch or the drawer", async () => {
    answer = byLevel;
    draw(at(REF));
    fireEvent.click(await screen.findByRole("button", { name: /^web Deployment.*, details/ }));
    await screen.findByRole("dialog", { name: "web, Deployment" });
    // The Filters panel sits on the plain surface, where this shade reads 4.7:1; the map and drawer sit on raised ones.
    const offPanel = [...document.querySelectorAll(".text-ink-300")].filter((el) => !el.closest('aside[aria-label="Topology filters"]'));
    expect(offPanel).toHaveLength(0);
  });

  it("greys a kind the reader cannot list in a shade that still reads 4.5:1 on the Filters panel", async () => {
    answer = byLevel;
    draw(at(REF));
    await screen.findByRole("button", { name: /^web Deployment.*, details/ });
    const row = screen.getByRole("complementary", { name: "Topology filters" }).querySelector('[data-no-access][data-kind-row="Secret"]') as HTMLElement;
    expect(row.textContent).toContain("no access");
    expect(row.className).toContain("text-ink-300");
    expect(row.querySelectorAll(".text-ink-400")).toHaveLength(0);
  });
});
