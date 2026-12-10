// @vitest-environment jsdom
import "./flowTestEnv";
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ToastCtx } from "@/components/toastContext";
import { Canvas, Legend } from "./Canvas";
import { NODE_H, NODE_W, type LineStyle, type MapEdge, type MapLayout } from "./viewport";

afterEach(cleanup);

function edge(key: string, from: string, to: string, mid: MapEdge["mid"], kind = "routes_to"): MapEdge {
  return { key, from, to, label: "Routes to · 2", title: `${from} routes to ${to}`, kind, sides: "both", count: 1, path: "M 288 44 L 400 44", mid, badge: [344, 44] };
}

function plan(): MapLayout {
  const boxes = new Map([
    ["a", { id: "a", x: 0, y: 0, w: NODE_W, h: NODE_H }],
    ["b", { id: "b", x: 400, y: 0, w: NODE_W, h: NODE_H }],
    ["c", { id: "c", x: 0, y: 200, w: NODE_W, h: NODE_H }],
  ]);
  return { width: 700, height: 300, boxes, edges: [edge("a>b", "a", "b", null), edge("a>c", "a", "c", [144, 150], "uses")], frames: [] };
}

/** `n` cards in one long row, so the map opens much smaller than its cards. */
function row(n: number): MapLayout {
  const boxes = new Map(Array.from({ length: n }, (_, i) => [`n${i}`, { id: `n${i}`, x: i * (NODE_W + 40), y: 0, w: NODE_W, h: NODE_H }]));
  return { width: n * (NODE_W + 40), height: NODE_H, boxes, edges: [], frames: [] };
}

function draw(active: string | null = null, extra: Partial<Parameters<typeof Canvas>[0]> = {}) {
  render(
    <ToastCtx.Provider value={{ push: vi.fn() }}>
      <Canvas layout={plan()} label="Test map" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="test" active={active} {...extra} />
    </ToastCtx.Provider>,
  );
}

const edgeEl = (key: string) => document.querySelector(`[data-link="${key}"]`)?.closest(".react-flow__edge") as Element;

describe("Canvas line words", () => {
  it("shows words with no clear spot beside the pointer on hover, never on the map", async () => {
    draw();
    await waitFor(() => expect(edgeEl("a>b")).toBeTruthy());
    fireEvent.mouseEnter(edgeEl("a>b"), { clientX: 120, clientY: 60 });
    const words = await waitFor(() => {
      const el = document.querySelector('[data-edge-label="a>b"]') as HTMLElement | null;
      expect(el).toBeTruthy();
      return el as HTMLElement;
    });
    expect(words.getAttribute("data-edge-label-at")).toBe("pointer");
    expect(words.style.transform).not.toContain("-50%");
    fireEvent.mouseLeave(edgeEl("a>b"));
    await waitFor(() => expect(document.querySelector('[data-edge-label="a>b"]')).toBeNull());
  });

  it("keeps words with a clear spot on the line", async () => {
    draw();
    await waitFor(() => expect(edgeEl("a>c")).toBeTruthy());
    fireEvent.mouseEnter(edgeEl("a>c"), { clientX: 120, clientY: 160 });
    const words = await waitFor(() => {
      const el = document.querySelector('[data-edge-label="a>c"]') as HTMLElement | null;
      expect(el).toBeTruthy();
      return el as HTMLElement;
    });
    expect(words.getAttribute("data-edge-label-at")).toBe("line");
    expect(words.style.transform).toContain("translate(144px, 150px)");
  });

  it("shows a selected card's words only where they have a clear spot", async () => {
    draw("a");
    await waitFor(() => expect(document.querySelector('[data-edge-label="a>c"]')).toBeTruthy());
    expect(document.querySelector('[data-edge-label="a>b"]')).toBeNull();
  });
});

describe("Canvas line styles", () => {
  it("draws every line plain and solid when the page names no style", async () => {
    draw();
    await waitFor(() => expect(document.querySelector('[data-link="a>c"]')).toBeTruthy());
    for (const key of ["a>b", "a>c"]) {
      const g = document.querySelector(`[data-link="${key}"]`) as Element;
      expect(g.getAttribute("data-tone")).toBe("plain");
      expect(g.getAttribute("data-dash")).toBeNull();
    }
  });

  it("draws each line in the style the page gives it", async () => {
    const lineStyle = (e: MapEdge): LineStyle => (e.kind === "uses" ? { tone: "muted", dash: "4 4", name: "config" } : { tone: "plain", name: "traffic" });
    draw(null, { lineStyle });
    await waitFor(() => expect(document.querySelector('[data-link="a>c"]')).toBeTruthy());
    const config = document.querySelector('[data-link="a>c"]') as Element;
    expect(config.getAttribute("data-tone")).toBe("muted");
    expect(config.querySelector("path")?.getAttribute("stroke-dasharray")).toBe("4 4");
    expect(config.querySelector("title")?.textContent).toBe("a routes to c, config");
    expect(document.querySelector('[data-link="a>b"]')?.querySelector("path")?.getAttribute("stroke-dasharray")).toBeNull();
  });
});

describe("Canvas minimap and toolbar", () => {
  it("shows the overview map from 25 cards, not below", async () => {
    const { unmount } = render(
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={row(24)} label="Small" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" />
      </ToastCtx.Provider>,
    );
    await waitFor(() => expect(screen.getByRole("button", { name: "Overview map" })).toBeTruthy());
    expect(screen.getByRole("button", { name: "Overview map" }).getAttribute("aria-pressed")).toBe("false");
    expect(document.querySelector(".react-flow__minimap")).toBeNull();
    unmount();
    render(
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={row(25)} label="Large" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" />
      </ToastCtx.Provider>,
    );
    await waitFor(() => expect(document.querySelector(".react-flow__minimap")).toBeTruthy());
    expect(screen.getByRole("button", { name: "Overview map" }).getAttribute("aria-pressed")).toBe("true");
  });

  it("folds the overview map away while the details drawer is open", async () => {
    render(
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={row(30)} label="Large" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" drawerOpen />
      </ToastCtx.Provider>,
    );
    await waitFor(() => expect(screen.getByRole("button", { name: "Overview map" })).toBeTruthy());
    expect(document.querySelector(".react-flow__minimap")).toBeNull();
    expect((screen.getByRole("button", { name: "Overview map" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("offers zoom, fit and download in a bar above the map, labelled for the keyboard", async () => {
    draw();
    for (const name of ["Zoom in", "Zoom out", "Fit all cards in view", "Download the map"]) expect(screen.getByRole("button", { name })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Download the map" }));
    await waitFor(() => expect(screen.getByRole("group", { name: "Download as" })).toBeTruthy());
    expect(document.activeElement?.textContent).toBe("PNG image");
    fireEvent.keyDown(document.activeElement as Element, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("group", { name: "Download as" })).toBeNull());
    expect(document.activeElement?.getAttribute("aria-label")).toBe("Download the map");
  });
});

describe("Canvas keyboard", () => {
  const viewport = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;

  it("brings a card reached from the keyboard into view, and never moves one pressed with the pointer", async () => {
    render(
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={row(30)} label="Large" readable={0.7} renderNode={(id) => <button type="button">{id}</button>} describe={() => undefined} fileName="t" />
      </ToastCtx.Provider>,
    );
    const far = await screen.findByRole("button", { name: "n29" });
    await waitFor(() => expect(viewport()).toContain("scale(0.7)"));
    const opened = viewport();
    fireEvent.pointerDown(far);
    far.focus();
    expect(viewport()).toBe(opened);
    far.blur();
    fireEvent.keyDown(document.body, { key: "Tab" });
    far.focus();
    await waitFor(() => expect(viewport()).not.toBe(opened));
    expect(viewport()).toContain("scale(0.7)");
  });
});

describe("Canvas beside the details drawer", () => {
  const transform = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;
  const viewportOf = () => {
    const m = /translate\((-?[\d.]+)px, ?(-?[\d.]+)px\) scale\(([\d.]+)\)/.exec(transform());
    return m ? { x: Number(m[1]), y: Number(m[2]), zoom: Number(m[3]) } : null;
  };
  /** Three cards in a row, the last on the right, as Focus draws what a resource points at. */
  function three(): MapLayout {
    const boxes = new Map(["a", "b", "c"].map((id, i) => [id, { id, x: 24 + i * 340, y: 24, w: NODE_W, h: NODE_H }]));
    return { width: 24 + 2 * 340 + NODE_W + 24, height: NODE_H + 48, boxes, edges: [], frames: [] };
  }
  // One layout for every render, as the page keeps it: a new layout is a new map and opens fitted again.
  const focus = three();
  function tree(drawerOpen: boolean, reveal: string | null) {
    return (
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={focus} label="Focus" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" drawerOpen={drawerOpen} reveal={reveal} active={reveal} />
      </ToastCtx.Provider>
    );
  }

  it("opens centred in the pane as drawn, and keeps a panned view when only the pane's height changes", async () => {
    // jsdom lays nothing out, so the pane's drawn height comes from this seam.
    let paneHeight = 0;
    const spy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? paneHeight : 0;
    });
    try {
      draw(null, { navigation: true });
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const contentTop = viewportOf()!.y;
      cleanup();

      paneHeight = 900;
      draw(null, { navigation: true });
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      expect(viewportOf()!.y).toBeGreaterThan(contentTop);

      const fitted = transform();
      fireEvent.click(screen.getByRole("button", { name: "Pan topology left" }));
      await waitFor(() => expect(transform()).not.toBe(fitted));
      const panned = transform();
      paneHeight = 1200;
      act(() => {
        window.dispatchEvent(new Event("resize"));
      });
      expect(transform()).toBe(panned);
    } finally {
      spy.mockRestore();
    }
  });

  it("fits a new, shorter map inside the pane's new height", async () => {
    // The pane is as tall as its floor, as it is when nothing stretches it; jsdom lays nothing out, so this seam reads it.
    const spy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? parseFloat(this.style.minHeight) || 0 : 0;
    });
    const column = (n: number): MapLayout => {
      const boxes = new Map(Array.from({ length: n }, (_, i) => [`c${i}`, { id: `c${i}`, x: 24, y: 24 + i * (NODE_H + 60), w: NODE_W, h: NODE_H }]));
      return { width: NODE_W + 48, height: 48 + n * (NODE_H + 60) - 60, boxes, edges: [], frames: [] };
    };
    const at = (layout: MapLayout) => (
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={layout} label="Focus" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" />
      </ToastCtx.Provider>
    );
    try {
      const tall = column(6);
      const { rerender } = render(at(tall));
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const pane = document.querySelector("[data-map-pane]") as HTMLElement;
      const tallHeight = parseFloat(pane.style.minHeight);

      const short = column(1);
      rerender(at(short));
      const shortHeight = parseFloat(pane.style.minHeight);
      expect(shortHeight).toBeLessThan(tallHeight);
      await waitFor(() => {
        const v = viewportOf()!;
        expect(v.y).toBeGreaterThanOrEqual(0);
        expect(v.y + short.height * v.zoom).toBeLessThanOrEqual(shortHeight);
      });
    } finally {
      spy.mockRestore();
    }
  });

  it("moves a tall pane's floor on a resize that changes only the window's height, and keeps the user's view", async () => {
    const media = Object.getOwnPropertyDescriptor(window, "matchMedia");
    const windowHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
    const setWindowHeight = (h: number) => Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: h });
    // A screen wide enough for a side panel, where a tall pane's floor is three quarters of the window.
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: q.includes("min-width: 768px"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
    try {
      setWindowHeight(800);
      draw(null, { navigation: true, tall: true });
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const pane = document.querySelector("[data-map-pane]") as HTMLElement;
      expect(pane.style.minHeight).toBe("600px");

      const fitted = transform();
      fireEvent.click(screen.getByRole("button", { name: "Pan topology left" }));
      await waitFor(() => expect(transform()).not.toBe(fitted));
      const panned = transform();
      setWindowHeight(640);
      act(() => {
        window.dispatchEvent(new Event("resize"));
      });
      expect(pane.style.minHeight).toBe("480px");
      expect(transform()).toBe(panned);
    } finally {
      if (media) Object.defineProperty(window, "matchMedia", media);
      else Reflect.deleteProperty(window, "matchMedia");
      if (windowHeight) Object.defineProperty(window, "innerHeight", windowHeight);
    }
  });

  it("sizes a tall pane to the window's room below the pane's top, so the page does not scroll", async () => {
    const media = Object.getOwnPropertyDescriptor(window, "matchMedia");
    const windowHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
    Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: 900 });
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: q.includes("min-width: 768px"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
    // The header, tabs and path above the pane: jsdom lays nothing out, so this seam places the pane.
    let paneTop = 300;
    const rect = HTMLElement.prototype.getBoundingClientRect;
    const spy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? new DOMRect(0, paneTop, 1000, 0) : rect.call(this);
    });
    try {
      draw(null, { tall: true });
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const pane = document.querySelector("[data-map-pane]") as HTMLElement;
      // 900 px of window, less the 300 px above the pane and the line key and padding under it.
      expect(pane.style.minHeight).toBe("520px");
      // Little room left: the pane keeps a usable height and the page scrolls instead.
      paneTop = 700;
      act(() => {
        window.dispatchEvent(new Event("resize"));
      });
      expect(pane.style.minHeight).toBe("320px");
    } finally {
      spy.mockRestore();
      if (media) Object.defineProperty(window, "matchMedia", media);
      else Reflect.deleteProperty(window, "matchMedia");
      if (windowHeight) Object.defineProperty(window, "innerHeight", windowHeight);
    }
  });

  it("measures a tall pane's top again when content above it changes height", async () => {
    const media = Object.getOwnPropertyDescriptor(window, "matchMedia");
    const windowHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
    Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: 900 });
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: q.includes("min-width: 768px"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
    // An observer that reports when the test says an element changed size.
    const watched: Array<{ el: Element; report: () => void }> = [];
    class Watcher {
      constructor(private readonly report: ResizeObserverCallback) {}
      observe(el: Element) {
        watched.push({ el, report: () => this.report([], this as unknown as ResizeObserver) });
      }
      unobserve() {}
      disconnect() {}
    }
    vi.stubGlobal("ResizeObserver", Watcher);
    let paneTop = 300;
    const rect = HTMLElement.prototype.getBoundingClientRect;
    const spy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? new DOMRect(0, paneTop, 1000, 0) : rect.call(this);
    });
    try {
      render(
        <ToastCtx.Provider value={{ push: vi.fn() }}>
          <section data-page>
            <Canvas layout={plan()} label="Test map" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="test" tall />
          </section>
        </ToastCtx.Provider>,
      );
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const pane = document.querySelector("[data-map-pane]") as HTMLElement;
      expect(pane.style.minHeight).toBe("520px");
      // A notice appears above the map: the page section grows, the pane moves down and keeps its size.
      paneTop = 400;
      const page = document.querySelector("[data-page]")!;
      act(() => watched.filter((w) => w.el === page).forEach((w) => w.report()));
      expect(pane.style.minHeight).toBe("420px");
    } finally {
      spy.mockRestore();
      vi.unstubAllGlobals();
      if (media) Object.defineProperty(window, "matchMedia", media);
      else Reflect.deleteProperty(window, "matchMedia");
      if (windowHeight) Object.defineProperty(window, "innerHeight", windowHeight);
    }
  });

  it("keeps every card whole beside the open drawer, and returns to the earlier view on close", async () => {
    const { rerender } = render(tree(false, null));
    await waitFor(() => expect(viewportOf(), transform()).not.toBeNull());
    const opened = transform();
    rerender(tree(true, "c"));
    await waitFor(() => expect(transform()).not.toBe(opened));
    const v = viewportOf()!;
    // The pane is 960 px wide (jsdom measures nothing) and the drawer covers its right 384 px.
    for (const b of focus.boxes.values()) {
      expect(b.x * v.zoom + v.x, b.id).toBeGreaterThanOrEqual(0);
      expect((b.x + b.w) * v.zoom + v.x, b.id).toBeLessThanOrEqual(960 - 384);
    }
    rerender(tree(false, null));
    await waitFor(() => expect(transform()).toBe(opened));
  });
});

describe("Canvas line words for a selected card", () => {
  it("shows the selected card's words only where they overlap no other words", async () => {
    const boxes = new Map([
      ["a", { id: "a", x: 0, y: 0, w: NODE_W, h: NODE_H }],
      ["b", { id: "b", x: 600, y: 0, w: NODE_W, h: NODE_H }],
      ["c", { id: "c", x: 600, y: 200, w: NODE_W, h: NODE_H }],
    ]);
    const layout: MapLayout = { width: 900, height: 300, boxes, edges: [edge("a>b", "a", "b", [440, 150]), edge("a>c", "a", "c", [446, 154])], frames: [] };
    render(
      <ToastCtx.Provider value={{ push: vi.fn() }}>
        <Canvas layout={layout} label="Crowded" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" active="a" />
      </ToastCtx.Provider>,
    );
    await waitFor(() => expect(document.querySelectorAll("[data-edge-label]")).toHaveLength(1));
    expect(document.querySelector("[data-edge-label]")?.getAttribute("data-edge-label")).toBe("a>b");
  });
});

describe("Legend", () => {
  it("names only the styles the level draws, out of the page's keys", () => {
    render(
      <Legend
        keys={["traffic", "unread"]}
        legend={[
          { id: "traffic", label: "Traffic" },
          { id: "owns", label: "Owns", thin: true },
          { id: "unread", label: "Not read", dash: "3 3", muted: true },
        ]}
      />,
    );
    const items = [...document.querySelectorAll("[data-key]")].map((el) => el.getAttribute("data-key"));
    expect(items).toEqual(["traffic", "unread"]);
    expect(document.querySelector('[data-key="unread"] line')?.getAttribute("stroke-dasharray")).toBe("3 3");
  });
});
