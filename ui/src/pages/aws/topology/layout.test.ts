import { describe, expect, it, vi } from "vitest";
import type { TopologyLink, TopologyNode } from "@/lib/awsEstate";
import { accountsTopology, focusTopology, groupsTopology, TG } from "../shared/estateFixtures";
import { curveMiddle, curvePath, type Pt } from "./dagreLayout";
import { CANVAS_MAX_AREA, CANVAS_MAX_SIDE, downloadMap, esc, fitText, MapExportError, mapSvg, pngScale, type Palette } from "./exportMap";
import {
  bundleLinks,
  labelWidth,
  mapWords,
  canvasHeight,
  layoutAccounts,
  layoutFocus,
  layoutGroups,
  lineStates,
  linkStyle,
  FIT_PAD,
  NODE_H,
  NODE_W,
  freeCorner,
  openingViewport,
  ORG_FRAME,
  revealViewport,
  pickLayout,
  besidePointer,
  OTHER_COLUMN,
  type Box,
  type MapLayout,
} from "./layout";

function overlaps(a: { x: number; y: number; w: number; h: number }, b: { x: number; y: number; w: number; h: number }): boolean {
  return a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
}

function noOverlap(boxes: Map<string, Box>) {
  const list = [...boxes.values()];
  for (let i = 0; i < list.length; i++)
    for (let j = i + 1; j < list.length; j++) expect(overlaps(list[i], list[j]), `${list[i].id} / ${list[j].id}`).toBe(false);
}

function within(inner: Box, outer: Box): boolean {
  return inner.x >= outer.x && inner.y >= outer.y && inner.x + inner.w <= outer.x + outer.w && inner.y + inner.h <= outer.y + outer.h;
}

/** Points along an SVG path made of M and C commands, 24 per curve. */
function samples(d: string): Pt[] {
  const nums = d.match(/-?\d+(\.\d+)?/g)?.map(Number) ?? [];
  const out: Pt[] = [];
  let p: Pt = [nums[0], nums[1]];
  for (let i = 2; i + 5 < nums.length + 0; i += 6) {
    const c1: Pt = [nums[i], nums[i + 1]];
    const c2: Pt = [nums[i + 2], nums[i + 3]];
    const q: Pt = [nums[i + 4], nums[i + 5]];
    for (let k = 0; k <= 24; k++) {
      const t = k / 24;
      const u = 1 - t;
      out.push([
        u * u * u * p[0] + 3 * u * u * t * c1[0] + 3 * u * t * t * c2[0] + t * t * t * q[0],
        u * u * u * p[1] + 3 * u * u * t * c1[1] + 3 * u * t * t * c2[1] + t * t * t * q[1],
      ]);
    }
    p = q;
  }
  return out;
}

/** No line passes through a card other than its own two ends (cards shrunk by 2 px for the curve's width). */
function linesClearOfCards(plan: MapLayout) {
  for (const e of plan.edges) {
    expect(e.path, e.key).toMatch(/^M /);
    for (const [x, y] of samples(e.path))
      for (const b of plan.boxes.values()) {
        if (b.id === e.from || b.id === e.to) continue;
        const inside = x > b.x + 2 && x < b.x + b.w - 2 && y > b.y + 2 && y < b.y + b.h - 2;
        expect(inside, `${e.key.replace("\u0000", " / ")} through card ${b.id} at ${Math.round(x)},${Math.round(y)}`).toBe(false);
      }
  }
}

function manyAccounts(n: number): { nodes: TopologyNode[]; links: TopologyLink[] } {
  return {
    nodes: Array.from({ length: n }, (_, i) => ({ id: `account:${100000000000 + i}`, kind: "account" as const, name: `a${i}`, label: "connected" as const })),
    links: Array.from({ length: n - 1 }, (_, i) => ({
      from: `account:${100000000001 + i}`,
      to: "account:100000000000",
      type: "attached_to_transit",
      kind: "configured" as const,
      count: 1,
      both_sides: 1,
      seen_from: "both" as const,
    })),
  };
}

/** Five kinds of link between two accounts, one-side links out of the organization, a dangling end. */
function denseAccounts() {
  const ids = ["platform", "prod", "network", "data"];
  const nodes: TopologyNode[] = [
    ...ids.map((n) => ({ id: `account:${n}`, kind: "account" as const, name: n, label: "connected" as const, role: n === "network" ? ("hub" as const) : undefined })),
    { id: "account:mgmt", kind: "account", name: "mgmt", label: "same_org" },
    ...[1, 2, 3, 4, 5].map((i) => ({ id: `account:u${i}`, kind: "account" as const, name: `u${i}`, label: "unknown" as const })),
    { id: "other:host", kind: "other", name: "host", dangling: true },
  ];
  const link = (from: string, to: string, type: string, seen: "both" | "one" = "both"): TopologyLink => ({
    from: `account:${from}`,
    to: to.startsWith("other:") ? to : `account:${to}`,
    type,
    kind: type === "trusts" ? "may_access" : "configured",
    count: 3,
    both_sides: seen === "both" ? 3 : 0,
    seen_from: seen,
  });
  const links: TopologyLink[] = [
    ...["shared_via", "trusts", "alias_of", "attached_to_transit", "may_access"].map((t) => link("platform", "network", t)),
    ...["shared_via", "attached_to_transit"].map((t) => link("prod", "network", t)),
    ...["shared_via", "attached_to_transit"].map((t) => link("data", "network", t)),
    link("prod", "data", "may_access"),
    link("platform", "mgmt", "trusts", "one"),
    ...[1, 2, 3, 4, 5].map((i) => link(i % 2 ? "prod" : "data", `u${i}`, "trusts", "one")),
    link("network", "other:host", "alias_of", "one"),
  ];
  return { nodes, links };
}

/** A larger groups estate from a fixed seed: a dozen groups, outside accounts and mixed links. */
function seeded(seed: number) {
  let x = seed;
  const rnd = () => (x = (x * 1103515245 + 12345) % 2147483648) / 2147483648;
  const groups = Array.from({ length: 12 }, (_, i) => ({ id: `group:a/g${i}`, kind: "group" as const, name: `g${i}`, group: i === 11 ? "ungrouped" : `g${i}` }));
  const pills = Array.from({ length: 5 }, (_, i) => ({ id: `account:p${i}`, kind: "account" as const, name: `p${i}` }));
  const all = [...groups, ...pills];
  const types = ["in_vpc", "in_subnet", "uses_security_group", "shared_via", "attached_to_transit", "trusts", "dead_letter"];
  const ls: TopologyLink[] = Array.from({ length: 28 }, () => {
    const from = all[Math.floor(rnd() * all.length)].id;
    const to = all[Math.floor(rnd() * all.length)].id;
    return { from, to, type: types[Math.floor(rnd() * types.length)], kind: "configured" as const, count: 1 + Math.floor(rnd() * 4), both_sides: 0, seen_from: rnd() > 0.7 ? ("one" as const) : ("" as const) };
  });
  return { nodes: all as TopologyNode[], links: ls };
}

describe("Accounts layout", () => {
  it("keeps the organization's accounts inside its frame and the other accounts in a column to its right", () => {
    const v = accountsTopology();
    const plan = layoutAccounts(v.nodes, v.links);
    noOverlap(plan.boxes);
    const frame = plan.frames.find((f) => f.id === ORG_FRAME) as Box;
    const column = plan.frames.find((f) => f.id === OTHER_COLUMN) as Box;
    expect(column.x).toBeGreaterThan(frame.x + frame.w);
    for (const n of plan.inside) expect(within(plan.boxes.get(n.id) as Box, frame), n.id).toBe(true);
    for (const n of plan.outside) expect(within(plan.boxes.get(n.id) as Box, column), n.id).toBe(true);
    expect(plan.width).toBeGreaterThanOrEqual(column.x + column.w);
  });

  it("puts the hub in the first column and its spokes after it", () => {
    const { nodes, links } = denseAccounts();
    const plan = layoutAccounts(nodes, links);
    const hub = plan.boxes.get("account:network") as Box;
    for (const s of ["platform", "prod", "data"]) expect((plan.boxes.get(`account:${s}`) as Box).x, s).toBeGreaterThan(hub.x);
  });

  it("keeps 1 to 40 accounts apart, every card one size", () => {
    for (const n of [1, 2, 3, 4, 5, 6, 12, 40]) {
      const m = manyAccounts(n);
      const plan = layoutAccounts(m.nodes, m.links);
      noOverlap(plan.boxes);
      expect(plan.boxes.size).toBe(n);
      for (const b of plan.boxes.values()) expect([b.w, b.h]).toEqual([NODE_W, NODE_H]);
    }
  });

  it("bundles every pair into one line with a count, and an account's outside links into one line to the column", () => {
    const { nodes, links } = denseAccounts();
    const plan = layoutAccounts(nodes, links);
    const pairs = new Set(plan.edges.map((l) => [l.from, l.to].sort().join("|")));
    expect(pairs.size).toBe(plan.edges.length);
    const pn = plan.edges.find((l) => [l.from, l.to].sort().join("|") === "account:network|account:platform");
    expect(pn?.title.split(", ")).toHaveLength(5);
    expect(pn?.count).toBe(5);
    expect(pn?.label).toBe("5 kinds of link");
    // prod reaches u1, u3, u5; data reaches u2, u4; network the dangling end: one counted line each, never one per account.
    const prod = plan.edges.find((l) => l.key === `account:prod\u0000${OTHER_COLUMN}`);
    expect(prod?.count).toBe(3);
    expect(prod?.label).toBe("To 3 other accounts");
    expect(prod?.sides).toBe("one");
    expect(plan.edges.filter((l) => l.to === OTHER_COLUMN)).toHaveLength(3);
  });

  it("draws every line clear of the cards it does not join", () => {
    linesClearOfCards(layoutAccounts(denseAccounts().nodes, denseAccounts().links));
    const v = accountsTopology();
    linesClearOfCards(layoutAccounts(v.nodes, v.links));
  });

  it("places Other accounts under the organization when asked, every line clear of the cards", () => {
    for (const { nodes, links } of [denseAccounts(), { nodes: accountsTopology().nodes, links: accountsTopology().links }]) {
      const plan = layoutAccounts(nodes, links, "below");
      noOverlap(plan.boxes);
      linesClearOfCards(plan);
      const frame = plan.frames.find((f) => f.id === ORG_FRAME)!;
      const column = plan.frames.find((f) => f.id === OTHER_COLUMN)!;
      expect(column.y).toBeGreaterThan(frame.y + frame.h);
      for (const n of plan.outside) expect(within(plan.boxes.get(n.id) as Box, column), n.id).toBe(true);
      // Narrower than beside: it fits a wide view at a larger zoom.
      const beside = layoutAccounts(nodes, links);
      expect(plan.width).toBeLessThan(beside.width);
    }
  });

  it("lays out the same answer the same way every time", () => {
    const { nodes, links } = denseAccounts();
    const a = layoutAccounts(nodes, links);
    const b = layoutAccounts(nodes, links);
    expect([...b.boxes.values()]).toEqual([...a.boxes.values()]);
    expect(b.edges.map((e) => e.path)).toEqual(a.edges.map((e) => e.path));
  });
});

describe("Groups and Focus layouts", () => {
  it("keeps groups, Ungrouped and the outside ends apart", () => {
    const isGroup = (n: TopologyNode) => n.kind === "group";
    const v = groupsTopology();
    noOverlap(layoutGroups(v.nodes, v.links, isGroup).boxes);
    const many = Array.from({ length: 30 }, (_, i) => ({ id: `group:1/prefix:g${i}-`, kind: "group" as const, name: `g${i}`, group: `prefix:g${i}-`, rule: "prefix" }));
    const pills = Array.from({ length: 8 }, (_, i) => ({ id: `account:${i}`, kind: "account" as const, name: `x${i}` }));
    const links = pills.map((p, i) => ({ from: p.id, to: many[i].id, type: "trusts", kind: "may_access" as const, count: 1, both_sides: 0, seen_from: "one" as const }));
    noOverlap(layoutGroups([...many, ...pills], links, isGroup).boxes);
  });

  it.each([1, 7, 42, 1234])("a seeded estate (%i) keeps cards apart and lines clear of cards", (seed) => {
    const { nodes, links } = seeded(seed);
    const plan = layoutGroups(nodes, links, (n) => n.kind === "group");
    noOverlap(plan.boxes);
    linesClearOfCards(plan);
  });

  it("puts what points at the resource on its left and what it points at on its right", () => {
    const v = focusTopology();
    const plan = layoutFocus(v.nodes, v.links, TG);
    noOverlap(plan.boxes);
    linesClearOfCards(plan);
    expect(plan.depth.get(TG)).toBe(0);
    expect(plan.center).toBe(TG);
    const x = (id: string) => (plan.boxes.get(id) as Box).x;
    expect(x("lb")).toBeLessThan(x(TG));
    expect(x("dns")).toBeLessThan(x(TG));
    expect(x("svc")).toBeGreaterThan(x(TG));
    expect(x("td")).toBeGreaterThan(x("svc"));
  });

  it.each([1, 7, 42])("top to bottom, a seeded estate (%i) keeps cards apart and lines clear of cards", (seed) => {
    const { nodes, links } = seeded(seed);
    const plan = layoutGroups(nodes, links, (n) => n.kind === "group", 3, "TB");
    expect(plan.direction).toBe("TB");
    noOverlap(plan.boxes);
    linesClearOfCards(plan);
    for (const b of plan.boxes.values()) expect([b.w, b.h]).toEqual([NODE_W, NODE_H]);
  });

  it("top to bottom, puts what points at the resource above it and what it points at below", () => {
    const v = focusTopology();
    const plan = layoutFocus(v.nodes, v.links, TG, "TB");
    noOverlap(plan.boxes);
    linesClearOfCards(plan);
    const y = (id: string) => (plan.boxes.get(id) as Box).y;
    expect(y("lb")).toBeLessThan(y(TG));
    expect(y("svc")).toBeGreaterThan(y(TG));
  });

  it("draws top to bottom only when that opens clearly larger in the view", () => {
    const v = focusTopology();
    const lr = layoutFocus(v.nodes, v.links, TG);
    const tb = layoutFocus(v.nodes, v.links, TG, "TB");
    expect(pickLayout([lr, tb], { width: 3000, height: 500 })).toBe(lr);
    expect(pickLayout([lr, tb], { width: 500, height: 1200 })).toBe(tb);
  });

  it("puts words that follow the pointer beside it, clear of any card", () => {
    const card = { x: 100, y: 116, w: 288, h: 88 };
    // Below right of the pointer is a card: the words go above it instead.
    expect(besidePointer({ x: 100, y: 100 }, 80, [card])).toEqual({ x: 112, y: 64 });
    // Nothing in the way: below right.
    expect(besidePointer({ x: 100, y: 100 }, 80, [])).toEqual({ x: 112, y: 116 });
    // Boxed in everywhere: the first spot.
    expect(besidePointer({ x: 100, y: 100 }, 80, [{ x: -1000, y: -1000, w: 3000, h: 3000 }])).toEqual({ x: 112, y: 116 });
  });

  it("takes the layout that opens whole at the readable zoom, even when only a little larger", () => {
    const sized = (width: number): MapLayout => ({ width, height: 100, boxes: new Map(), edges: [], frames: [] });
    const size = { width: 1000, height: 1000 };
    const beside = sized(Math.round((1000 - FIT_PAD.left - FIT_PAD.right) / 0.58));
    const below = sized(Math.round((1000 - FIT_PAD.left - FIT_PAD.right) / 0.62));
    expect(openingViewport(beside, size).zoom).toBeLessThan(0.6);
    expect(openingViewport(below, size).zoom).toBeGreaterThanOrEqual(0.6);
    expect(pickLayout([beside, below], size)).toBe(beside);
    expect(pickLayout([beside, below], size, 0.6)).toBe(below);
    // Both already whole at the zoom: the first stays.
    expect(pickLayout([below, sized(Math.round((1000 - FIT_PAD.left - FIT_PAD.right) / 0.64))], size, 0.6)).toBe(below);
  });

  it("lays out three hundred resources without overlap", () => {
    const nodes: TopologyNode[] = Array.from({ length: 300 }, (_, i) => ({ id: `r${i}`, kind: "resource", name: `r${i}`, type: "instance" }));
    // A tree three levels deep, with some cross links, like a 3-hop view.
    const links: TopologyLink[] = nodes.slice(1).map((n, i) => ({ from: `r${Math.floor(i / 7)}`, to: n.id, type: "in_subnet", kind: "configured", count: 1, both_sides: 0 }));
    for (let i = 5; i < 300; i += 37) links.push({ from: `r${i}`, to: `r${(i * 7) % 300}`, type: "uses_security_group", kind: "configured", count: 1, both_sides: 0 });
    const plan = layoutFocus(nodes, links, "r0");
    expect(plan.boxes.size).toBe(300);
    noOverlap(plan.boxes);
  });
});

describe("lines", () => {
  it("words a link as its kind and count, a capped count as a lower bound", () => {
    const l = (over: Partial<TopologyLink>): TopologyLink => ({ from: "a", to: "b", type: "uses_security_group", kind: "configured", count: 1, both_sides: 0, ...over });
    const one = mapWords(l({}), "detail");
    expect(mapWords(l({ count: 3 }), "detail")).toBe(`${one} · 3`);
    expect(mapWords(l({ count: 1, count_capped: true }), "detail")).toBe(`${one} · 2+`);
    expect(mapWords(l({ count: 3, sources: { "kms:GetKeyPolicy": 2, "ecr:GetRepositoryPolicy": 1 } }), "summary")).toBe("KMS key 2, ECR repository 1");
  });

  it.each([
    ["Accounts", () => layoutAccounts(denseAccounts().nodes, denseAccounts().links)],
    ["Accounts (fixture)", () => layoutAccounts(accountsTopology().nodes, accountsTopology().links)],
    ["Focus", () => layoutFocus(focusTopology().nodes, focusTopology().links, TG)],
    ["Focus top to bottom", () => layoutFocus(focusTopology().nodes, focusTopology().links, TG, "TB")],
    ["Groups (seed 7)", () => layoutGroups(seeded(7).nodes, seeded(7).links, (n) => n.kind === "group")],
  ])("%s: counts sit clear of cards and of each other, words clear of cards, every line inside the map", (_name, make) => {
    const plan = make();
    const cards = [...plan.boxes.values()];
    const badges = plan.edges.filter((e) => e.count > 1).map((e) => ({ key: e.key, at: e.badge }));
    for (const b of badges) {
      for (const c of cards) expect(overlaps({ x: b.at[0] - 10, y: b.at[1] - 10, w: 20, h: 20 }, c), `${b.key} count on ${c.id}`).toBe(false);
      for (const o of badges) if (o !== b) expect(Math.hypot(o.at[0] - b.at[0], o.at[1] - b.at[1]), `${b.key} count on ${o.key}`).toBeGreaterThanOrEqual(20);
    }
    for (const e of plan.edges) {
      const w = labelWidth(e.label);
      // Words with no clear spot have no place on the map; they follow the pointer instead.
      if (e.mid) {
        const box = { x: e.mid[0] - w / 2, y: e.mid[1] - 10, w, h: 20 };
        expect(cards.filter((c) => overlaps(box, c)).map((c) => c.id), `${e.key} words on a card`).toEqual([]);
      }
      for (const [x, y] of samples(e.path)) {
        expect(x, e.key).toBeGreaterThanOrEqual(0);
        expect(y, e.key).toBeGreaterThanOrEqual(0);
        expect(x, e.key).toBeLessThanOrEqual(plan.width);
        expect(y, e.key).toBeLessThanOrEqual(plan.height);
      }
    }
  });

  it("keeps a hub's spokes in one column on Accounts, so the overview stays narrow", () => {
    const { nodes, links } = denseAccounts();
    const plan = layoutAccounts(nodes, links);
    const xs = new Set(["platform", "prod", "data"].map((n) => (plan.boxes.get(`account:${n}`) as Box).x));
    expect(xs.size).toBe(1);
    linesClearOfCards(plan);
  });

  it("draws no loop round a column in Focus: links within one hop of each other run between columns", () => {
    for (const plan of [layoutFocus(focusTopology().nodes, focusTopology().links, TG)]) {
      for (const e of plan.edges) {
        const a = plan.boxes.get(e.from);
        const b = plan.boxes.get(e.to);
        if (a && b) expect(Math.abs(a.x - b.x), e.key).toBeGreaterThanOrEqual(NODE_W);
      }
    }
  });

  it("fans the lines into Other accounts in the order the accounts stand, one end each", () => {
    const plan = layoutAccounts(denseAccounts().nodes, denseAccounts().links);
    const ends = plan.edges
      .filter((e) => e.to === OTHER_COLUMN)
      .map((e) => {
        const nums = e.path.match(/-?\d+(\.\d+)?/g)!.map(Number);
        const from = plan.boxes.get(e.from)!;
        return { fromY: from.y, endY: nums[nums.length - 1] };
      })
      .sort((p, q) => p.fromY - q.fromY);
    expect(new Set(ends.map((e) => e.endY)).size).toBe(ends.length);
    for (let i = 1; i < ends.length; i++) expect(ends[i].endY).toBeGreaterThan(ends[i - 1].endY);
  });

  it("draws one side in amber over any kind, and may access unlike configured", () => {
    expect(linkStyle("configured", "one").tone).toBe("warn");
    expect(linkStyle("may_access", "both").dash).toBe("2 4");
    expect(linkStyle("configured", "both").dash).toBeUndefined();
    expect(linkStyle("inferred", "both").tone).toBe("plain");
  });

  it("bundles links between the same two cards whichever way they point", () => {
    const l = (from: string, to: string, type: string): TopologyLink => ({ from, to, type, kind: "configured", count: 1, both_sides: 0 });
    const b = bundleLinks([l("a", "b", "in_vpc"), l("b", "a", "in_subnet"), l("a", "c", "in_vpc"), l("a", "a", "in_vpc")], new Set(["a", "b", "c"]), "summary");
    expect(b).toHaveLength(2);
    expect(b.find((x) => x.to === "b")?.count).toBe(2);
  });

  it("leaves a card level and arrives level, through every waypoint", () => {
    const d = curvePath([
      [0, 0],
      [100, 50],
      [200, 50],
    ]);
    expect(d).toBe("M 0 0 C 50 0 50 50 100 50 C 150 50 150 50 200 50");
    expect(curveMiddle([[0, 0], [100, 40]])).toEqual([50, 20]);
    expect(curveMiddle([[0, 0], [100, 50], [200, 50]])).toEqual([100, 50]);
  });

  it("loops two cards of one column out of their right side, inside the gap", () => {
    const d = curvePath([[248, 32], [248, 116]], true);
    const xs = samples(d).map(([x]) => x);
    expect(Math.min(...xs)).toBeGreaterThanOrEqual(248);
    expect(Math.max(...xs)).toBeLessThan(248 + 96);
  });

  it("lights the lines of the hovered or selected card and dims the rest", () => {
    const edges = layoutFocus(focusTopology().nodes, focusTopology().links, TG).edges;
    const states = lineStates(edges, TG);
    for (const e of edges) expect(states.get(e.key), e.key).toBe(e.from === TG || e.to === TG ? "active" : "dim");
    expect(new Set(lineStates(edges, null).values())).toEqual(new Set(["idle"]));
  });
});

describe("opening view", () => {
  const free = (size: { width: number; height: number }) => ({ w: size.width - FIT_PAD.left - FIT_PAD.right, h: size.height - FIT_PAD.top - FIT_PAD.bottom });

  it("centres a map that fits in the space the controls leave, at most at full size", () => {
    const size = { width: 1000, height: 500 };
    const v = openingViewport({ width: 600, height: 300 }, size);
    expect(v.zoom).toBe(1);
    expect(v.x).toBe(Math.round(FIT_PAD.left + (free(size).w - 600) / 2));
    expect(v.y).toBe(Math.round(FIT_PAD.top + (free(size).h - 300) / 2));
  });

  it("opens every card in view however large the map, keeping the controls' corner clear", () => {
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
    // A map that fits at a readable zoom still opens whole.
    expect(openingViewport({ width: 600, height: 300 }, size, { readable: 0.75 })).toEqual(openingViewport({ width: 600, height: 300 }, size));
  });

  it("opens a Focus map too big to read whole at the readable zoom on its resource, without empty space past the map", () => {
    const v = focusTopology();
    const plan = layoutFocus(v.nodes, v.links, TG);
    const size = { width: 520, height: 400 };
    const at = openingViewport(plan, size, { readable: 0.7 });
    expect(at.zoom).toBe(0.7);
    const b = plan.boxes.get(TG) as Box;
    // The resource is fully in view, and no empty band shows past the map's left or top edge.
    expect(b.x * at.zoom + at.x).toBeGreaterThanOrEqual(0);
    expect((b.x + b.w) * at.zoom + at.x).toBeLessThanOrEqual(size.width - FIT_PAD.right);
    expect(b.y * at.zoom + at.y).toBeGreaterThanOrEqual(0);
    expect((b.y + b.h) * at.zoom + at.y).toBeLessThanOrEqual(size.height);
    // Wider than the view: its left edge stays at the padding, never pulled right into empty space.
    expect(plan.width * at.zoom).toBeGreaterThan(size.width - FIT_PAD.left - FIT_PAD.right);
    expect(at.x).toBeLessThanOrEqual(FIT_PAD.left);
  });

  it("opens Focus with every hop in view", () => {
    const v = focusTopology();
    const plan = layoutFocus(v.nodes, v.links, TG);
    for (const size of [
      { width: 782, height: 560 },
      { width: 342, height: 400 },
    ]) {
      const at = openingViewport(plan, size);
      for (const b of plan.boxes.values()) {
        expect(b.x * at.zoom + at.x, b.id).toBeGreaterThanOrEqual(0);
        expect((b.x + b.w) * at.zoom + at.x, b.id).toBeLessThanOrEqual(size.width - FIT_PAD.right + 1);
        expect(b.y * at.zoom + at.y, b.id).toBeGreaterThanOrEqual(0);
        expect((b.y + b.h) * at.zoom + at.y, b.id).toBeLessThanOrEqual(size.height);
      }
    }
  });

  it("puts the minimap in a corner no card is under, or nowhere", () => {
    const boxes = new Map([["a", { id: "a", x: 0, y: 0, w: 300, h: 80 }]]);
    const v = { x: 0, y: 0, zoom: 1 };
    // The card sits top-left: bottom-right is free.
    expect(freeCorner({ boxes }, v, { width: 800, height: 400 }, { w: 168, h: 112 })).toBe("bottom-right");
    // A card in the bottom-right corner moves it to the next free corner.
    const busy = new Map([...boxes, ["b", { id: "b", x: 600, y: 300, w: 200, h: 100 }]]);
    expect(freeCorner({ boxes: busy }, v, { width: 800, height: 400 }, { w: 168, h: 112 })).toBe("bottom-left");
    // Cards in every corner: no place for it.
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
    // Already clear of the drawer: no pan.
    expect(revealViewport({ ...box, x: 100 }, v, size, 384)).toBeNull();
  });

  it("sizes the map to its content, between 320 px and the cap", () => {
    expect(canvasHeight({ width: 500, height: 100 }, 1000, 720)).toBe(320);
    expect(canvasHeight({ width: 500, height: 500 }, 1000, 720)).toBe(500 + FIT_PAD.top + FIT_PAD.bottom);
    expect(canvasHeight({ width: 500, height: 5000 }, 1000, 720)).toBe(720);
  });
});

describe("download", () => {
  const palette: Palette = { background: "#fff", card: "#eee", border: "#ccc", text: "#111", muted: "#666", accent: "#00f", warn: "#f90" };

  it("draws every frame, line and card, in the theme's colours", () => {
    const v = accountsTopology();
    const plan = layoutAccounts(v.nodes, v.links);
    const svg = mapSvg(plan, (id) => ({ title: `<${id}>`, subtitle: "line & more", dashed: id.includes("other") }), palette);
    expect(svg.startsWith("<svg xmlns=\"http://www.w3.org/2000/svg\"")).toBe(true);
    expect(svg.match(/<path /g)).toHaveLength(plan.edges.length);
    expect(svg.match(/<rect /g)).toHaveLength(1 + plan.frames.length + plan.boxes.size);
    expect(svg).toContain("ORGANIZATION");
    expect(svg).toContain("&lt;account:");
    expect(svg).toContain("line &amp; more");
    expect(svg).not.toMatch(/<account:/);
    // One-side lines in the warning colour.
    expect(svg).toContain('stroke="#f90"');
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
    // A side past the limit at 2x: the scale drops to fit 32,767 px.
    const wide = pngScale(20_000, 300) as number;
    expect(wide).toBeLessThan(2);
    expect(Math.ceil(20_000 * wide)).toBeLessThanOrEqual(CANVAS_MAX_SIDE);
    // An area past the limit at 2x: the scale drops to fit it.
    const big = pngScale(4000, 3000) as number;
    expect(Math.ceil(4000 * big) * Math.ceil(3000 * big)).toBeLessThanOrEqual(CANVAS_MAX_AREA);
    expect(big).toBeGreaterThanOrEqual(1);
    // Too big to read even at half size: no PNG.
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
    expect(esc("a\u0000b\u0007c\uFFFE d\uD800e & <f>")).toBe("abc de &amp; &lt;f&gt;");
    expect(esc("tab\tok 😀")).toBe("tab\tok 😀");
  });
});
