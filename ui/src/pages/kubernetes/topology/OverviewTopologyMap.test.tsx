// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { OverviewTopologyMap } from "./OverviewTopologyMap";
import { MINI_MAP_LIMIT } from "./miniMapView";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const sync = { state: "ready", age_s: 0, partial: false };
function namespaces(): KubernetesTopologyView {
  const ns = (name: string, health = "ok") => ({ id: `ns:${name}`, type: "namespace" as const, name, namespace: name, health, broken: 0, counts: { Pod: 3 } });
  return {
    level: "namespaces",
    cards: [ns("edge"), ns("payments"), ns("shop", "critical")],
    edges: [{ id: "ns:edge>ns:shop:routes-to", from: "ns:edge", to: "ns:shop", type: "routes-to", count: 2 }],
    not_read: [],
    cluster_wide: true,
    sync,
  };
}

/** Answers the namespaces read with `body`, once `release` is called. */
function serve(status: number, body: unknown) {
  let release!: () => void;
  const ready = new Promise<void>((resolve) => (release = resolve));
  const asked: URL[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string) => {
      asked.push(new URL(input, "http://versus.test"));
      await ready;
      return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    }),
  );
  return { release, asked };
}

function draw(onOpen = vi.fn()) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <OverviewTopologyMap onOpen={onOpen} />
    </QueryClientProvider>,
  );
  return onOpen;
}

const box = () => document.querySelector("[data-mini-map]") as HTMLElement;

describe("Overview topology mini-map", () => {
  it("keeps its height from the first render to the drawn map, so nothing below it moves", async () => {
    const answer = serve(200, namespaces());
    draw();
    expect(box().style.height).toBe("176px");
    expect(box().getAttribute("aria-busy")).toBe("true");
    expect(screen.queryByRole("button")).toBeNull();
    answer.release();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(3));
    expect(box().style.height).toBe("176px");
    expect(box().hasAttribute("aria-busy")).toBe(false);
    expect(answer.asked.map((u) => `${u.pathname}?${u.searchParams}`)).toEqual(["/api/admin/kubernetes/topology?level=namespaces"]);
  });

  it("draws the namespaces level as a still picture, without the interactive map", async () => {
    serve(200, namespaces()).release();
    draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(3));
    expect(document.querySelectorAll("[data-mini-line]")).toHaveLength(1);
    expect(document.querySelector('[data-mini-card="ns:shop"] circle')?.getAttribute("class")).toContain("fill-sev-critical");
    expect(document.querySelector('[data-mini-card="ns:shop"] text')?.textContent).toBe("shop");
    expect(document.querySelector(".react-flow")).toBeNull();
  });

  it("leaves the wheel to the Overview page over the mini-map, which no wheel or drag moves", async () => {
    serve(200, namespaces()).release();
    draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(3));
    const picture = document.querySelector("[data-mini-map-drawing]") as SVGElement;
    const before = picture.getAttribute("viewBox");
    for (const target of [picture, screen.getByRole("button", { name: "Open the map" })]) {
      const ev = new WheelEvent("wheel", { deltaY: 120, bubbles: true, cancelable: true });
      target.dispatchEvent(ev);
      expect(ev.defaultPrevented).toBe(false);
    }
    expect(picture.getAttribute("viewBox")).toBe(before);
    expect(document.querySelector(".react-flow__pane")).toBeNull();
    expect(screen.queryByText(/Scroll to move/)).toBeNull();
  });

  it("opens the Topology tab when pressed", async () => {
    serve(200, namespaces()).release();
    const onOpen = draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(3));
    const open = screen.getByRole("button", { name: "Open the map" });
    // The namespace names are drawn beside the button, not inside it.
    expect(open.textContent).toBe("");
    expect(open.contains(document.querySelector("[data-mini-map-drawing]"))).toBe(false);
    fireEvent.click(open);
    expect(onOpen).toHaveBeenCalledTimes(1);
  });

  it("draws only the broken cards and the first others of a 5,000-card answer, with the count left out", async () => {
    const many = Array.from({ length: 5000 }, (_, i) => {
      const name = `ns-${String(i).padStart(4, "0")}`;
      return { id: `ns:${name}`, type: "namespace" as const, name, namespace: name, health: i === 4321 ? "critical" : "ok", broken: i === 4999 ? 2 : 0, counts: { Pod: 1 } };
    });
    serve(200, { ...namespaces(), cards: many, edges: [{ id: "a", from: "ns:ns-4999", to: "ns:ns-0000", type: "routes-to", count: 1 }, { id: "b", from: "ns:ns-2000", to: "ns:ns-0000", type: "routes-to", count: 1 }] }).release();
    draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(MINI_MAP_LIMIT));
    // The broken and critical namespaces are drawn however far down the list they come.
    expect(document.querySelector('[data-mini-card="ns:ns-4999"]')).toBeTruthy();
    expect(document.querySelector('[data-mini-card="ns:ns-4321"]')).toBeTruthy();
    expect(document.querySelector('[data-mini-card="ns:ns-2000"]')).toBeNull();
    // Only lines between drawn cards.
    expect(document.querySelectorAll("[data-mini-line]")).toHaveLength(1);
    expect(document.querySelector("[data-mini-more]")?.textContent).toBe(`+${(5000 - MINI_MAP_LIMIT).toLocaleString()}`);
  });

  it("counts what the server left out of a cut answer in the number not drawn", async () => {
    const many = Array.from({ length: 100 }, (_, i) => ({ id: `ns:n-${String(i).padStart(3, "0")}`, type: "namespace" as const, name: `n-${i}`, namespace: `n-${i}`, health: "ok", broken: 0, counts: { Pod: 1 } }));
    serve(200, { ...namespaces(), cards: many, edges: [], truncated: { shown: 100, total: 7342 } }).release();
    draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(MINI_MAP_LIMIT));
    expect(document.querySelector("[data-mini-more]")?.textContent).toBe(`+${(7342 - MINI_MAP_LIMIT).toLocaleString()}`);
  });

  it("still opens the tab when there is nothing to draw, at the same height", async () => {
    serve(200, { ...namespaces(), cards: [], edges: [] }).release();
    const onOpen = draw();
    const open = await screen.findByRole("button", { name: "Open the map" });
    // The button carries no text of its own, so its name never has to match words it does not show.
    expect(open.textContent).toBe("");
    expect(box().textContent).toBe("Open the map");
    expect(box().style.height).toBe("176px");
    fireEvent.click(open);
    expect(onOpen).toHaveBeenCalledTimes(1);
  });

  it("still opens the tab when the read fails", async () => {
    serve(503, { error: "down", code: "history_store_unavailable" }).release();
    const onOpen = draw();
    fireEvent.click(await screen.findByRole("button", { name: "Open the map" }));
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(box().style.height).toBe("176px");
  });

  it("treats an answer without cards as nothing to draw, and the Overview keeps working", async () => {
    // A list-shaped answer (no cards, no edges) is what a stray catch-all route returns.
    serve(200, { items: [], totals: {}, sync }).release();
    const onOpen = draw();
    const open = await screen.findByRole("button", { name: "Open the map" });
    expect(box().textContent).toBe("Open the map");
    expect(document.querySelector("[data-testid=error-boundary]")).toBeNull();
    fireEvent.click(open);
    expect(onOpen).toHaveBeenCalledTimes(1);
  });

  it("draws the cards of an answer that leaves out its edges", async () => {
    const noEdges: Partial<KubernetesTopologyView> = namespaces();
    delete noEdges.edges;
    serve(200, noEdges).release();
    draw();
    await waitFor(() => expect(document.querySelectorAll("[data-mini-card]")).toHaveLength(3));
    expect(document.querySelectorAll("[data-mini-line]")).toHaveLength(0);
  });

  it("contains a card it cannot draw to the map, keeping a way into the tab", async () => {
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    // A card with no name makes the drawing itself throw.
    serve(200, { ...namespaces(), cards: [{ id: "ns:odd", type: "namespace", broken: 0, counts: null, name: null }] }).release();
    const onOpen = draw();
    await waitFor(() => expect(box().textContent).toBe("Open the map"));
    fireEvent.click(screen.getByRole("button", { name: "Open the map" }));
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(box().style.height).toBe("176px");
    error.mockRestore();
  });
});
