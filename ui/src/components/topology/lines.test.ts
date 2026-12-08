import { describe, expect, it } from "vitest";
import { curveMiddle, curvePath } from "./dagreLayout";
import { hopDepth, layLines, type LineBundle } from "./lines";
import { NODE_H, NODE_W } from "./viewport";
import { linesThroughCards, overlapping, samples } from "./mapTestShapes";

function bundle(from: string, to: string, count = 1): LineBundle {
  return { key: `${from}>${to}`, from, to, label: "routes to", title: `${from} routes to ${to}`, kind: "routes-to", count };
}

/** A fixed-seed graph of `n` cards and `m` lines. */
function seeded(n: number, m: number, seed: number) {
  let x = seed;
  const rnd = () => (x = (x * 1103515245 + 12345) % 2147483648) / 2147483648;
  const ids = Array.from({ length: n }, (_, i) => `c${i}`);
  const seen = new Set<string>();
  const bundles: LineBundle[] = [];
  for (let i = 0; i < m; i++) {
    const a = ids[Math.floor(rnd() * n)];
    const b = ids[Math.floor(rnd() * n)];
    const key = [a, b].sort().join(">");
    if (a === b || seen.has(key)) continue;
    seen.add(key);
    bundles.push({ ...bundle(a, b, 1 + Math.floor(rnd() * 3)), key });
  }
  return { ids, bundles };
}

describe("dagre placement", () => {
  it("leaves a card level and arrives level, through every waypoint", () => {
    expect(curvePath([[0, 0], [100, 50], [200, 50]])).toBe("M 0 0 C 50 0 50 50 100 50 C 150 50 150 50 200 50");
    expect(curveMiddle([[0, 0], [100, 40]])).toEqual([50, 20]);
    expect(curveMiddle([[0, 0], [100, 50], [200, 50]])).toEqual([100, 50]);
  });

  it("loops two cards of one column out of their right side, inside the gap", () => {
    const xs = samples(curvePath([[248, 32], [248, 116]], true)).map(([x]) => x);
    expect(Math.min(...xs)).toBeGreaterThanOrEqual(248);
    expect(Math.max(...xs)).toBeLessThan(248 + 96);
  });

  it("lays out three hundred cards without overlap, every line clear of the cards it does not join", () => {
    const { ids, bundles } = seeded(300, 260, 7);
    const plan = layLines(ids, bundles, null, 6);
    expect(plan.boxes.size).toBe(300);
    expect(overlapping(plan.boxes)).toEqual([]);
    expect(linesThroughCards(plan)).toEqual([]);
  });

  it("lays out the same input the same way every time", () => {
    const { ids, bundles } = seeded(40, 50, 3);
    const a = layLines(ids, bundles, null, 3);
    const b = layLines(ids, bundles, null, 3);
    expect([...b.boxes]).toEqual([...a.boxes]);
    expect(b.edges).toEqual(a.edges);
  });

  it("puts cards with no line in a grid under the graph", () => {
    const plan = layLines(["a", "b", "x", "y"], [bundle("a", "b")], null, 2);
    const linked = Math.max(plan.boxes.get("a")!.y, plan.boxes.get("b")!.y);
    expect(plan.boxes.get("x")!.y).toBeGreaterThan(linked);
    expect(plan.boxes.get("y")!.y).toBe(plan.boxes.get("x")!.y);
  });

  it("puts lower depth on the left, whichever way the line points", () => {
    const depth = hopDepth(new Set(["root", "up", "down"]), [{ from: "up", to: "root" }, { from: "root", to: "down" }], "root", true);
    expect(depth.get("up")).toBe(-1);
    expect(depth.get("down")).toBe(1);
    const plan = layLines(["root", "up", "down"], [bundle("root", "up"), bundle("root", "down")], depth, 3);
    expect(plan.boxes.get("up")!.x).toBeLessThan(plan.boxes.get("root")!.x);
    expect(plan.boxes.get("down")!.x).toBeGreaterThan(plan.boxes.get("root")!.x);
  });

  it("top to bottom keeps the card size and runs each line from one row down to another", () => {
    const plan = layLines(["a", "b", "c"], [bundle("a", "b"), bundle("b", "c")], null, 3, "TB");
    expect(plan.direction).toBe("TB");
    expect(overlapping(plan.boxes)).toEqual([]);
    for (const b of plan.boxes.values()) expect([b.w, b.h]).toEqual([NODE_W, NODE_H]);
    expect(plan.boxes.get("a")!.y).toBeLessThan(plan.boxes.get("b")!.y);
    expect(plan.boxes.get("b")!.y).toBeLessThan(plan.boxes.get("c")!.y);
  });

  it("puts a line's count where it covers no card", () => {
    const plan = layLines(["a", "b", "c"], [bundle("a", "b", 4), bundle("a", "c", 2)], null, 3);
    for (const e of plan.edges)
      for (const b of plan.boxes.values()) {
        const inside = e.badge[0] > b.x && e.badge[0] < b.x + b.w && e.badge[1] > b.y && e.badge[1] < b.y + b.h;
        expect(inside, `${e.key} on ${b.id}`).toBe(false);
      }
  });
});
