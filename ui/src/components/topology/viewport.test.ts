import { describe, expect, it } from "vitest";
import { besidePointer, canvasHeight, FIT_PAD, freeCorner, labelWidth, lineStates, openingViewport, pickLayout, revealViewport, type Box, type MapEdge, type MapLayout } from "./viewport";

const free = (size: { width: number; height: number }) => ({ w: size.width - FIT_PAD.left - FIT_PAD.right, h: size.height - FIT_PAD.top - FIT_PAD.bottom });

function line(key: string, from: string, to: string): MapEdge {
  return { key, from, to, label: "", title: "", kind: "x", count: 1, path: "M 0 0", mid: null, badge: [0, 0] };
}

describe("opening view", () => {
  it("centres a map that fits in the space the controls leave, at most at full size", () => {
    const size = { width: 1000, height: 500 };
    const v = openingViewport({ width: 600, height: 300 }, size);
    expect(v.zoom).toBe(1);
    expect(v.x).toBe(Math.round(FIT_PAD.left + (free(size).w - 600) / 2));
    expect(v.y).toBe(Math.round(FIT_PAD.top + (free(size).h - 300) / 2));
  });

  it("opens every card in view however large the map", () => {
    const size = { width: 800, height: 600 };
    for (const [w, h] of [
      [4000, 2000],
      [600, 9000],
      [20_000, 300],
    ]) {
      const v = openingViewport({ width: w, height: h }, size);
      expect(v.x, `${w}x${h}`).toBeGreaterThanOrEqual(FIT_PAD.left - 1);
      expect(v.y, `${w}x${h}`).toBeGreaterThanOrEqual(FIT_PAD.top - 1);
      expect(v.x + w * v.zoom, `${w}x${h}`).toBeLessThanOrEqual(size.width - FIT_PAD.right + 1);
      expect(v.y + h * v.zoom, `${w}x${h}`).toBeLessThanOrEqual(size.height - FIT_PAD.bottom + 1);
    }
  });

  it("opens a level that asks for readable cards no smaller than that, from the top-left", () => {
    const size = { width: 800, height: 600 };
    expect(openingViewport({ width: 4000, height: 2000 }, size, { readable: 0.75 })).toEqual({ zoom: 0.75, x: FIT_PAD.left, y: FIT_PAD.top });
    expect(openingViewport({ width: 600, height: 300 }, size, { readable: 0.75 })).toEqual(openingViewport({ width: 600, height: 300 }, size));
  });

  it("opens a map too big to read whole on its centre card, without empty space past the map", () => {
    const centre: Box = { id: "c", x: 1500, y: 400, w: 288, h: 88 };
    const plan = { width: 3000, height: 900, boxes: new Map([["c", centre]]), center: "c" };
    const size = { width: 520, height: 400 };
    const at = openingViewport(plan, size, { readable: 0.7 });
    expect(at.zoom).toBe(0.7);
    expect(centre.x * at.zoom + at.x).toBeGreaterThanOrEqual(0);
    expect((centre.x + centre.w) * at.zoom + at.x).toBeLessThanOrEqual(size.width - FIT_PAD.right);
    expect(at.x).toBeLessThanOrEqual(FIT_PAD.left);
  });

  it("opens a tall map on its centre card with no card cut by the top edge", () => {
    // A hub with a tall column of neighbours, as configuration every Deployment mounts draws.
    const centre: Box = { id: "c", x: 24, y: 2000, w: 288, h: 88 };
    const column = Array.from({ length: 40 }, (_, i): Box => ({ id: `n${i}`, x: 408, y: 24 + i * 108, w: 288, h: 88 }));
    const plan = { width: 720, height: 24 + 40 * 108, boxes: new Map([centre, ...column].map((b) => [b.id, b])), center: "c" };
    const size = { width: 1100, height: 700 };
    const at = openingViewport(plan, size, { readable: 0.7 });
    expect(at.zoom).toBe(0.7);
    for (const b of column) {
      const top = b.y * at.zoom + at.y;
      const bottom = (b.y + b.h) * at.zoom + at.y;
      expect(top < 0 && bottom > 0, `${b.id} cut by the top edge`).toBe(false);
    }
    expect(centre.y * at.zoom + at.y).toBeGreaterThanOrEqual(0);
    expect((centre.y + centre.h) * at.zoom + at.y).toBeLessThanOrEqual(size.height);
  });

  it("puts the minimap in a corner no card is under, or nowhere", () => {
    const boxes = new Map([["a", { id: "a", x: 0, y: 0, w: 300, h: 80 }]]);
    const v = { x: 0, y: 0, zoom: 1 };
    expect(freeCorner({ boxes }, v, { width: 800, height: 400 }, { w: 168, h: 112 })).toBe("bottom-right");
    const busy = new Map([...boxes, ["b", { id: "b", x: 600, y: 300, w: 200, h: 100 }]]);
    expect(freeCorner({ boxes: busy }, v, { width: 800, height: 400 }, { w: 168, h: 112 })).toBe("bottom-left");
    const full = new Map([["c", { id: "c", x: 0, y: 0, w: 800, h: 400 }]]);
    expect(freeCorner({ boxes: full }, v, { width: 800, height: 400 }, { w: 168, h: 112 })).toBeNull();
  });

  it("pans a card under a phone's bottom sheet into the visible top part", () => {
    const box = { id: "a", x: 20, y: 500, w: 288, h: 88 };
    const next = revealViewport(box, { x: 0, y: 0, zoom: 1 }, { width: 342, height: 700 }, 0, 16, 420)!;
    expect(box.y + next.y).toBeGreaterThanOrEqual(16);
    expect(box.y + box.h + next.y).toBeLessThanOrEqual(700 - 420 - 16);
  });

  it("pans a card under the drawer into the part it leaves visible, at the same zoom", () => {
    const box = { id: "a", x: 900, y: 100, w: 288, h: 88 };
    const v = { x: 0, y: 0, zoom: 1 };
    const size = { width: 1200, height: 600 };
    const next = revealViewport(box, v, size, 384)!;
    expect(next.zoom).toBe(1);
    expect(box.x + next.x).toBeGreaterThanOrEqual(16);
    expect(box.x + box.w + next.x).toBeLessThanOrEqual(1200 - 384 - 16);
    expect(next.y).toBe(0);
    expect(revealViewport({ ...box, x: 100 }, v, size, 384)).toBeNull();
  });

  it("sizes the map to its content, between 320 px and the cap", () => {
    expect(canvasHeight({ width: 500, height: 100 }, 1000, 720)).toBe(320);
    expect(canvasHeight({ width: 500, height: 500 }, 1000, 720)).toBe(500 + FIT_PAD.top + FIT_PAD.bottom);
    expect(canvasHeight({ width: 500, height: 5000 }, 1000, 720)).toBe(720);
  });

  it("takes another layout only when it opens clearly larger, or whole where the first cannot", () => {
    const base = { boxes: new Map(), edges: [], frames: [] };
    const wide: MapLayout = { ...base, width: 2000, height: 300 };
    const tall: MapLayout = { ...base, width: 1900, height: 300 };
    const size = { width: 400, height: 900 };
    expect(pickLayout([wide, tall], size)).toBe(wide);
    expect(pickLayout([wide, { ...base, width: 300, height: 2000 }], size)).not.toBe(wide);
    expect(pickLayout([wide, tall], size, 0.5)).toBe(tall);
  });
});

describe("lines and words", () => {
  it("lights the lines of the hovered or selected card and dims the rest", () => {
    const edges = [line("1", "a", "b"), line("2", "b", "c"), line("3", "c", "d")];
    const states = lineStates(edges, "b");
    expect([...states.values()]).toEqual(["active", "active", "dim"]);
    expect(new Set(lineStates(edges, null).values())).toEqual(new Set(["idle"]));
  });

  it("puts words that follow the pointer beside it, clear of any card", () => {
    const w = labelWidth("Routes to · 3");
    const card = { x: 100, y: 100, w: 288, h: 88 };
    const at = besidePointer({ x: 90, y: 90 }, w, [card]);
    const clear = at.x + w <= card.x || at.x >= card.x + card.w || at.y + 20 <= card.y || at.y >= card.y + card.h;
    expect(clear).toBe(true);
  });
});
