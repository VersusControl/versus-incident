// @vitest-environment jsdom
import "./flowTestEnv";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { ToastCtx } from "@/components/toastContext";
import { Canvas } from "./Canvas";
import { NODE_H, NODE_W, type MapEdge, type MapLayout } from "./layout";

afterEach(cleanup);

function edge(key: string, from: string, to: string, mid: MapEdge["mid"]): MapEdge {
  return { key, from, to, label: "Routes to · 2", title: `${from} routes to ${to}`, kind: "routes_to", sides: "both", count: 1, path: "M 288 44 L 400 44", mid, badge: [344, 44] };
}

function plan(): MapLayout {
  const boxes = new Map([
    ["a", { id: "a", x: 0, y: 0, w: NODE_W, h: NODE_H }],
    ["b", { id: "b", x: 400, y: 0, w: NODE_W, h: NODE_H }],
    ["c", { id: "c", x: 0, y: 200, w: NODE_W, h: NODE_H }],
  ]);
  return { width: 700, height: 300, boxes, edges: [edge("a>b", "a", "b", null), edge("a>c", "a", "c", [144, 150])], frames: [] };
}

function draw(active: string | null = null) {
  render(
    <ToastCtx.Provider value={{ push: vi.fn() }}>
      <Canvas layout={plan()} label="Test map" renderNode={(id) => <div>{id}</div>} describe={() => undefined} fileName="test" active={active} />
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
