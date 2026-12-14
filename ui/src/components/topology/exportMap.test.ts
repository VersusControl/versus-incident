import { describe, expect, it, vi } from "vitest";
import { CANVAS_MAX_AREA, CANVAS_MAX_SIDE, downloadMap, esc, fitText, MapExportError, mapSvg, pngScale, type Palette } from "./exportMap";
import { layLines } from "./lines";
import type { MapLayout } from "./viewport";

const palette: Palette = { background: "#fff", card: "#eee", border: "#ccc", text: "#111", muted: "#666", accent: "#00f", warn: "#f90" };

function plan(): MapLayout {
  const base = layLines(
    ["a", "b", "c"],
    [
      { key: "a>b", from: "a", to: "b", label: "", title: "", kind: "routes-to", count: 1 },
      { key: "a>c", from: "a", to: "c", label: "", title: "", kind: "unread", count: 1 },
    ],
    null,
    3,
  );
  return { ...base, frames: [{ id: "f", x: 0, y: 0, w: 10, h: 10, title: "Cluster", heading: "cluster" }] };
}

describe("download", () => {
  it("draws every frame, line and card, in the theme's colours", () => {
    const p = plan();
    const svg = mapSvg(p, (id) => ({ title: `<${id}>`, subtitle: "line & more", dashed: id === "c" }), palette);
    expect(svg.startsWith('<svg xmlns="http://www.w3.org/2000/svg"')).toBe(true);
    expect(svg.match(/<path /g)).toHaveLength(p.edges.length);
    expect(svg.match(/<rect /g)).toHaveLength(1 + p.frames.length + p.boxes.size);
    expect(svg).toContain("CLUSTER");
    expect(svg).toContain("&lt;a&gt;");
    expect(svg).toContain("line &amp; more");
    expect(svg).not.toContain('stroke="#f90"');
  });

  it("draws each line in the style the page gives it", () => {
    const svg = mapSvg(plan(), () => ({ title: "x" }), palette, (e) => (e.kind === "unread" ? { tone: "muted", dash: "3 3", name: "not read" } : { tone: "warn", thin: true, name: "owns" }));
    expect(svg).toContain('stroke-dasharray="3 3" stroke-opacity="0.5"');
    expect(svg).toContain('stroke="#f90" stroke-width="1"');
  });

  it("cuts a long name with an ellipsis to fit its card", () => {
    expect(fitText("short", 200, 13)).toBe("short");
    const cut = fitText("production-workloads-eu-west-1-payments-and-checkout-platform", 216, 13);
    expect(cut.endsWith("…")).toBe(true);
    expect(cut.length).toBeLessThan(40);
  });

  it("draws the PNG from a data: URL, which the server's image policy allows", async () => {
    let src = "";
    class FailingImage {
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      set src(v: string) {
        src = v;
        queueMicrotask(() => this.onerror?.());
      }
    }
    vi.stubGlobal("Image", FailingImage);
    try {
      await downloadMap('<svg xmlns="http://www.w3.org/2000/svg"><text>a & b</text></svg>', { width: 100, height: 50 }, "map", "png").catch(() => undefined);
      expect(src.startsWith("data:image/svg+xml;charset=utf-8,")).toBe(true);
      expect(decodeURIComponent(src.slice(src.indexOf(",") + 1))).toContain("<text>a & b</text>");
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("draws a PNG at twice its size only while the browser's canvas limits allow", () => {
    expect(pngScale(1200, 800)).toBe(2);
    const wide = pngScale(20_000, 300) as number;
    expect(wide).toBeLessThan(2);
    expect(Math.ceil(20_000 * wide)).toBeLessThanOrEqual(CANVAS_MAX_SIDE);
    const big = pngScale(4000, 3000) as number;
    expect(Math.ceil(4000 * big) * Math.ceil(3000 * big)).toBeLessThanOrEqual(CANVAS_MAX_AREA);
    expect(big).toBeGreaterThanOrEqual(1);
    expect(pngScale(70_000, 1000)).toBeNull();
  });

  it("refuses a PNG too large to draw with an error that points to the SVG", async () => {
    const err = await downloadMap("<svg/>", { width: 70_000, height: 20_000 }, "map", "png").then(
      () => null,
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(MapExportError);
    expect((err as MapExportError).trySvg).toBe(true);
  });

  it("leaves out characters XML cannot hold, so the SVG always opens", () => {
    expect(esc("a\u0000b\u0007c￾ d\uD800e & <f>")).toBe("abc de &amp; &lt;f&gt;");
    expect(esc("tab\tok 😀")).toBe("tab\tok 😀");
  });
});
