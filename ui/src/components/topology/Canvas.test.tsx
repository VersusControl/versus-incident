// @vitest-environment jsdom
import "./flowTestEnv";
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ToastCtx } from "@/components/toastContext";
import { Canvas, Legend, SCROLL_HINT } from "./Canvas";
import { drawerViewport, NODE_H, NODE_W, openingViewport, panProps, type LineStyle, type MapEdge, type MapLayout } from "./viewport";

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

describe("Canvas drawer over a three-column chain", () => {
  /** A Service, its Deployment and three Pods, as a Deployment's focus map draws them: three columns, about 1,100 px wide. */
  function chain(): MapLayout {
    const col = (i: number) => 24 + i * (NODE_W + 96);
    const boxes = new Map([
      ["svc", { id: "svc", x: col(0), y: 132, w: NODE_W, h: NODE_H }],
      ["dep", { id: "dep", x: col(1), y: 132, w: NODE_W, h: NODE_H }],
      ...[0, 1, 2].map((i): [string, { id: string; x: number; y: number; w: number; h: number }] => [`pod${i}`, { id: `pod${i}`, x: col(2), y: 24 + i * (NODE_H + 20), w: NODE_W, h: NODE_H }]),
    ]);
    return { width: col(2) + NODE_W + 24, height: 24 + 3 * NODE_H + 2 * 20 + 24, boxes, edges: [], frames: [], center: "dep" };
  }
  const layout = chain();
  const tree = (drawerOpen: boolean) => (
    <ToastCtx.Provider value={{ push: vi.fn() }}>
      <Canvas layout={layout} label="Focus" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="t" drawerOpen={drawerOpen} reveal={drawerOpen ? "svc" : null} active={drawerOpen ? "svc" : null} />
      {drawerOpen && <div data-drawer-panel />}
    </ToastCtx.Provider>
  );
  const viewportOf = () => {
    const m = /translate\((-?[\d.]+)px, ?(-?[\d.]+)px\) scale\(([\d.]+)\)/.exec((document.querySelector(".react-flow__viewport") as HTMLElement).style.transform);
    return m ? { x: Number(m[1]), y: Number(m[2]), zoom: Number(m[3]) } : null;
  };

  it("keeps every card clear of a short drawer on a 1440 px window, where the part left of it is too narrow to read the map", async () => {
    // At 1440 px the Filters panel leaves the map a 958 px pane, 600 px tall; the drawer is a 360 by 168 px panel at its top right.
    const pane = { left: 457, top: 200, width: 958, height: 600 };
    const drawer = { left: 457 + 958 - 12 - 360, top: 200 + 12, width: 360, height: 168 };
    const rect = HTMLElement.prototype.getBoundingClientRect;
    const spy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.hasAttribute("data-map-pane")) return new DOMRect(pane.left, pane.top, pane.width, pane.height);
      if (this.hasAttribute("data-drawer-panel")) return new DOMRect(drawer.left, drawer.top, drawer.width, drawer.height);
      return rect.call(this);
    });
    const width = vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? pane.width : 0;
    });
    const height = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.hasAttribute("data-map-pane") ? pane.height : 0;
    });
    try {
      const { rerender } = render(tree(false));
      await waitFor(() => expect(viewportOf()).not.toBeNull());
      const opened = viewportOf()!;
      rerender(tree(true));
      await waitFor(() => expect(viewportOf()).not.toEqual(opened));
      const v = viewportOf()!;
      const free = { x: drawer.left - pane.left, y: drawer.top - pane.top, r: drawer.left - pane.left + drawer.width, b: drawer.top - pane.top + drawer.height };
      for (const b of layout.boxes.values()) {
        const left = b.x * v.zoom + v.x;
        const top = b.y * v.zoom + v.y;
        const right = left + b.w * v.zoom;
        const bottom = top + b.h * v.zoom;
        // Whole in the pane, and outside the drawer's rectangle.
        expect(left, b.id).toBeGreaterThanOrEqual(0);
        expect(right, b.id).toBeLessThanOrEqual(pane.width);
        expect(top, b.id).toBeGreaterThanOrEqual(0);
        expect(bottom, b.id).toBeLessThanOrEqual(pane.height);
        expect(right <= free.x || bottom <= free.y || left >= free.r || top >= free.b, `${b.id} under the drawer`).toBe(true);
      }
      expect(v.zoom).toBeGreaterThanOrEqual(0.5);
    } finally {
      spy.mockRestore();
      width.mockRestore();
      height.mockRestore();
    }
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

describe("Canvas wheel and drag", () => {
  const original = Object.getOwnPropertyDescriptor(window, "matchMedia");
  /** A mouse or trackpad, or a touch screen (coarse pointer). */
  const pointer = (coarse: boolean) =>
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: (q: string) => ({ matches: coarse && q.includes("pointer: coarse"), media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} }),
    });
  afterEach(() => {
    if (original) Object.defineProperty(window, "matchMedia", original);
    else Reflect.deleteProperty(window, "matchMedia");
  });
  const pane = () => document.querySelector(".react-flow__pane") as HTMLElement;
  const transform = () => (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;
  const scale = () => document.querySelector("[data-canvas]")?.getAttribute("data-scale");
  const wheel = (init: WheelEventInit) => {
    const ev = new WheelEvent("wheel", { bubbles: true, cancelable: true, ...init });
    act(() => {
      pane().dispatchEvent(ev);
    });
    return ev;
  };

  it("sets React Flow's pan and scroll for each wheel mode and pointer", () => {
    expect(panProps("pan", false)).toEqual({ panOnScroll: true, preventScrolling: true, panOnDrag: false, zoomOnScroll: false, zoomOnPinch: true });
    expect(panProps("pan", true)).toEqual({ panOnScroll: true, preventScrolling: true, panOnDrag: true, zoomOnScroll: false, zoomOnPinch: true });
    for (const coarse of [false, true]) expect(panProps("page", coarse)).toEqual({ panOnScroll: false, preventScrolling: false, panOnDrag: true, zoomOnScroll: false, zoomOnPinch: true });
  });

  it("moves the map on the wheel, keeps the wheel from the page, and no longer drags, with a mouse or trackpad", async () => {
    pointer(false);
    draw(null, { wheel: "pan" });
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(pane().classList.contains("draggable")).toBe(false);
    const before = transform();
    const zoom = scale();
    const ev = wheel({ deltaY: 120 });
    expect(ev.defaultPrevented).toBe(true);
    await waitFor(() => expect(transform()).not.toBe(before));
    expect(scale()).toBe(zoom);
  });

  it("zooms on Ctrl + wheel (a trackpad's pinch) when the wheel moves the map", async () => {
    pointer(false);
    draw(null, { wheel: "pan" });
    await waitFor(() => expect(pane()).toBeTruthy());
    const zoom = scale();
    wheel({ deltaY: -120, ctrlKey: true, clientX: 100, clientY: 100 });
    await waitFor(() => expect(scale()).not.toBe(zoom));
  });

  it("keeps drag on a touch screen, which has no wheel", async () => {
    pointer(true);
    draw(null, { wheel: "pan" });
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(pane().classList.contains("draggable")).toBe(true);
  });

  it("leaves the wheel to the page and drags the map by default", async () => {
    pointer(false);
    draw();
    await waitFor(() => expect(pane()).toBeTruthy());
    expect(pane().classList.contains("draggable")).toBe(true);
    const before = transform();
    const ev = wheel({ deltaY: 120 });
    expect(ev.defaultPrevented).toBe(false);
    expect(transform()).toBe(before);
  });

  it("says scroll moves the map when it does, and keeps the drag hint on a touch screen and by default", () => {
    pointer(false);
    const { unmount } = render(<Legend keys={[]} legend={[]} wheel="pan" />);
    expect(document.querySelector("[data-map-hint]")?.textContent).toBe(SCROLL_HINT);
    expect(SCROLL_HINT).toBe("Scroll to move, pinch or Ctrl + scroll to zoom");
    unmount();
    pointer(true);
    const touch = render(<Legend keys={[]} legend={[]} wheel="pan" />);
    expect(document.querySelector("[data-map-hint]")?.textContent).toBe("Drag to move, pinch or Ctrl + scroll to zoom");
    touch.unmount();
    pointer(false);
    render(<Legend keys={[]} legend={[]} />);
    expect(document.querySelector("[data-map-hint]")?.textContent).toBe("Drag to move, pinch or Ctrl + scroll to zoom");
  });
});

describe("drawerViewport", () => {
  const layout = { width: 1100, height: 350 };
  const size = { width: 958, height: 600 };
  it("fits left of the drawer when that reads at the floor, as before", () => {
    const wide = { width: 1600, height: 600 };
    const v = drawerViewport(layout, { x: 0, y: 0, zoom: 1 }, wide, { x: 1228, y: 12, w: 360, h: 168 }, 0.5)!;
    expect(v).toEqual(openingViewport(layout, { width: 1228, height: 600 }));
  });

  it("fits below a short drawer when the part left of it is too narrow", () => {
    const v = drawerViewport(layout, { x: 0, y: 0, zoom: 0.8 }, size, { x: 586, y: 12, w: 360, h: 168 }, 0.5)!;
    const below = openingViewport(layout, { width: 958, height: 420 });
    expect(v).toEqual({ zoom: below.zoom, x: below.x, y: below.y + 180 });
  });

  it("fits above a phone's bottom sheet, and gives up when no part reads at the floor", () => {
    const v = drawerViewport(layout, { x: 0, y: 0, zoom: 1 }, { width: 390, height: 600 }, { x: 0, y: 240, w: 390, h: 360 }, 0.2)!;
    expect(v).toEqual(openingViewport(layout, { width: 390, height: 240 }));
    expect(drawerViewport(layout, { x: 0, y: 0, zoom: 0.8 }, size, { x: 586, y: 12, w: 360, h: 580 }, 0.5)).toBeNull();
  });
});
