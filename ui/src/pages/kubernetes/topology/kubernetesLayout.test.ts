import { describe, expect, it } from "vitest";
import type { KubernetesTopologyCard, KubernetesTopologyEdge, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { assignSlots, bundleEdges, CROWDED_LINES, gridLayout, hopBands, layoutSignature, layoutView, looseColumns, placeView, POD_FRAME_FROM, slotId, unplaceLayout, type LayoutInput, type Slots } from "./kubernetesLayout";
import { NODE_W } from "@/components/topology/viewport";
import { kubernetesLineStyle, lineFamily, strongestFamily } from "./lineStyles";
import { cardHealth, cardName, cardResource, cardSubtitle, countsLine, healthDot } from "./cardText";

const e = (from: string, to: string, type: KubernetesTopologyEdge["type"], extra: Partial<KubernetesTopologyEdge> = {}): KubernetesTopologyEdge => ({ from, to, type, ...extra });

function view(): KubernetesTopologyView {
  const cards: KubernetesTopologyCard[] = ["ing", "svc", "res:Deployment/shop/dep", "cm", "hpa", "sec", "other"].map((id) => ({ id, type: "resource", kind: "X", name: id, broken: 0 }));
  const dep = "res:Deployment/shop/dep";
  return {
    level: "focus",
    ref: "Deployment/shop/dep",
    cards,
    edges: [e("ing", "svc", "routes-to"), e("svc", dep, "exposes"), e("hpa", dep, "scales"), e("cm", dep, "configures"), e(dep, "sec", "uses", { not_read: true }), e(dep, "cm", "uses")],
  };
}

const input = (v: KubernetesTopologyView) => JSON.parse(layoutSignature(v)) as LayoutInput;

describe("Kubernetes layout", () => {
  it("draws the same map whatever order the answer lists cards and links in", () => {
    const v = view();
    const shuffled = { ...v, cards: [...v.cards].reverse(), edges: [v.edges[3], v.edges[0], v.edges[5], v.edges[1], v.edges[4], v.edges[2]] };
    expect(layoutSignature(shuffled)).toBe(layoutSignature(v));
    const a = layoutView(input(v));
    const b = layoutView(input(shuffled));
    expect([...b.boxes].sort()).toEqual([...a.boxes].sort());
    expect(b.edges).toEqual(a.edges);
  });

  it("keeps the signature when only health or counts change, and changes it when a link does", () => {
    const v = view();
    expect(layoutSignature({ ...v, cards: v.cards.map((n) => ({ ...n, health: "critical", counts: { Pod: 9 } })) })).toBe(layoutSignature(v));
    expect(layoutSignature({ ...v, edges: v.edges.slice(1) })).not.toBe(layoutSignature(v));
  });

  it("puts what points at the focused resource on its left and what it points at on its right", () => {
    const plan = layoutView(input(view()));
    const x = (id: string) => plan.boxes.get(id)!.x;
    const dep = "res:Deployment/shop/dep";
    expect(x("svc")).toBeLessThan(x(dep));
    expect(x("ing")).toBeLessThan(x("svc"));
    expect(x("sec")).toBeGreaterThan(x(dep));
    expect(plan.center).toBe(dep);
  });

  it("bundles links between the same two cards into one line with their count, drawn as the strongest kind", () => {
    const [b] = bundleEdges([e("a", "b", "manages"), e("b", "a", "routes-to", { count: 2 })]);
    expect(b.count).toBe(3);
    expect(b.kind).toBe("traffic");
    expect(b.label).toBe("Manages, Routes to · 3");
    expect(bundleEdges([e("a", "b", "manages"), e("a", "b", "scales"), e("a", "b", "uses")])[0].label).toBe("3 kinds of link · 3");
    expect(bundleEdges([e("a", "b", "uses", { not_read: true })])[0].kind).toBe("unread");
    expect(bundleEdges([e("a", "b", "uses", { not_read: true }), e("a", "b", "manages")])[0].kind).toBe("owns");
  });
});

describe("Kubernetes layout on real-sized answers", () => {
  it("spreads a long kind-filtered grid across the pane instead of three columns down its left side", () => {
    const cards = Array.from({ length: 143 }, (_, i): KubernetesTopologyCard => ({ id: `res:Deployment/fsap/d${String(i).padStart(3, "0")}`, type: "resource", kind: "Deployment", name: `d${i}`, broken: 0 }));
    const plan = layoutView(input({ level: "groups", namespace: "fsap", group: "application", cards, edges: [] }));
    const columns = new Set([...plan.boxes.values()].map((b) => b.x));
    expect(columns.size).toBe(5);
    expect(plan.width).toBeGreaterThan(5 * 288);
    // A few cards keep the level's usual columns.
    expect(looseColumns(6, 3)).toBe(3);
    expect(looseColumns(28, 4)).toBe(4);
  });

  it("draws every line of a card with many of them thin and faint, and leaves a quiet card's lines as they are", () => {
    const hub = "res:ConfigMap/fsap/kube-root-ca.crt";
    const many = Array.from({ length: CROWDED_LINES + 1 }, (_, i) => `res:Deployment/fsap/d${String(i).padStart(2, "0")}`);
    const cards: KubernetesTopologyCard[] = [hub, ...many, "res:Service/fsap/a", "res:Deployment/fsap/a"].map((id) => ({ id, type: "resource", kind: "X", name: id, broken: 0 }));
    const edges = [...many.map((d) => e(hub, d, "configures")), e("res:Service/fsap/a", "res:Deployment/fsap/a", "exposes")];
    const plan = layoutView(input({ level: "focus", ref: "ConfigMap/fsap/kube-root-ca.crt", cards, edges }));
    const fan = plan.edges.filter((l) => l.from === hub || l.to === hub);
    expect(fan).toHaveLength(CROWDED_LINES + 1);
    for (const l of fan) expect(kubernetesLineStyle(l)).toMatchObject({ thin: true, tone: "muted", dash: "6 4" });
    const quiet = plan.edges.find((l) => l.from === "res:Service/fsap/a" || l.to === "res:Service/fsap/a")!;
    expect(kubernetesLineStyle(quiet)).toEqual({ tone: "plain", name: "traffic" });
    // At the limit, nothing changes.
    const few = layoutView(input({ level: "focus", ref: "ConfigMap/fsap/kube-root-ca.crt", cards, edges: edges.slice(1) }));
    for (const l of few.edges) expect(kubernetesLineStyle(l).tone).toBe("plain");
  });
});

describe("Kubernetes line styles", () => {
  it("draws traffic solid, ownership thin, config dashed and what is not read dashed and faint", () => {
    expect(["routes-to", "exposes"].map((t) => lineFamily(t as KubernetesTopologyEdge["type"]))).toEqual(["traffic", "traffic"]);
    expect(["manages", "scales"].map((t) => lineFamily(t as KubernetesTopologyEdge["type"]))).toEqual(["owns", "owns"]);
    expect(["configures", "uses"].map((t) => lineFamily(t as KubernetesTopologyEdge["type"]))).toEqual(["config", "config"]);
    expect(lineFamily("routes-to", true)).toBe("unread");
    const style = (kind: string) => kubernetesLineStyle({ key: "", from: "", to: "", label: "", title: "", kind, count: 1, path: "", mid: null, badge: [0, 0] });
    expect(style("traffic")).toEqual({ tone: "plain", name: "traffic" });
    expect(style("owns")).toEqual({ tone: "plain", thin: true, name: "owns" });
    expect(style("config").dash).toBeTruthy();
    expect(style("unread")).toMatchObject({ tone: "muted" });
    expect(style("unread").dash).toBeTruthy();
    expect(strongestFamily(["owns", "config"])).toBe("config");
  });
});

describe("card words", () => {
  it("shows the number after the kind, biggest first, and a workload's replicas or folded resources after its kind", () => {
    expect(countsLine({ Deployment: 2, Pod: 12, Service: 3, Secret: 1 })).toBe("Pod\u00a012 · Service\u00a03 · Deployment\u00a02");
    const card = (extra: Partial<KubernetesTopologyCard>): KubernetesTopologyCard => ({ id: "x", type: "resource", name: "web", broken: 0, ...extra });
    // A workload with replicas reads them in place of what it folds; a kind without them still lists what it folds.
    expect(cardSubtitle(card({ kind: "Deployment", collapsed: { count: 4, kinds: { ReplicaSet: 1, Pod: 3 }, health: "ok" } }))).toBe("Deployment · 0/0 ready");
    expect(cardSubtitle(card({ kind: "CronJob", collapsed: { count: 2, kinds: { Pod: 1, Job: 1 }, health: "ok" } }))).toBe("CronJob · Job\u00a01 · Pod\u00a01");
    expect(cardSubtitle(card({ kind: "Service", namespace: "payments", external: true }))).toBe("Service · payments");
    expect(cardSubtitle(card({ type: "not_read", kind: "Secret", reason: "forbidden" }))).toBe("Not read");
    expect(cardName(card({ type: "group", name: "~unattached", group: "~unattached" }))).toBe("Unattached config and volumes");
    expect(cardHealth(card({ health: "ok", collapsed: { count: 3, kinds: { Pod: 3 }, health: "critical" } }))).toBe("critical");
    expect(cardResource(card({ kind: "Deployment", namespace: "shop" }))).toEqual({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "web" });
    expect(cardResource(card({ type: "not_read", kind: "Secret" }))).toBeNull();
    expect([healthDot("critical"), healthDot("warning"), healthDot("ok"), healthDot(undefined)]).toEqual(["critical", "warn", null, null]);
  });
});

describe("grid layout for a crowded level", () => {
  it("bands Focus's cards by hop reading each link a fixed number of times, however many cards there are", () => {
    const root = "res:Deployment/ns/hub";
    const ids = [root, ...Array.from({ length: 2000 }, (_, i) => `res:Pod/ns/p-${i}`)];
    let reads = 0;
    // Each link counts every read of its ends.
    const links = ids.slice(1).map((id, i) => {
      const from = i % 2 ? root : id;
      const to = i % 2 ? id : root;
      return { get from() { reads++; return from; }, get to() { reads++; return to; } };
    });
    const bands = hopBands(ids, links, root);
    expect(bands.map((b) => b.length)).toEqual([1000, 1, 1000]);
    expect(bands[1]).toEqual([root]);
    expect(reads).toBeLessThanOrEqual(links.length * 4);
  });

  it("lays out 2,000 apps and their entry points with no card over another, entry points on the left", () => {
    const apps = Array.from({ length: 2000 }, (_, i) => ({ id: `app:big/a-${String(i).padStart(4, "0")}` }));
    const entries = Array.from({ length: 10 }, (_, i) => ({ id: `res:Ingress/big/in-${i}` }));
    const edges = entries.map((e, i) => ({ from: e.id, to: apps[i * 100].id, type: "routes-to" as const }));
    const map = gridLayout({ level: "groups", cards: [...apps, ...entries], edges });
    expect(map.boxes.size).toBe(2010);
    const boxes = [...map.boxes.values()];
    const cells = new Set(boxes.map((b) => `${b.x},${b.y}`));
    expect(cells.size).toBe(2010);
    const entryRight = Math.max(...entries.map((e) => (map.boxes.get(e.id)?.x ?? 0) + NODE_W));
    expect(Math.min(...apps.map((a) => map.boxes.get(a.id)?.x ?? 0))).toBeGreaterThan(entryRight);
    expect(map.edges).toHaveLength(10);
    for (const b of boxes) {
      expect(b.x + b.w).toBeLessThanOrEqual(map.width);
      expect(b.y + b.h).toBeLessThanOrEqual(map.height);
    }
    // Wider than tall, so it fills a desktop pane.
    expect(map.width).toBeGreaterThan(map.height);
  });

  it("puts Focus's cards in one band per hop, the resource in focus centred on", () => {
    const ref = "Deployment/ns/web";
    const hub = `res:${ref}`;
    const map = gridLayout({ level: "focus", ref, cards: [{ id: hub }, { id: "res:Service/ns/web" }, { id: "res:Pod/ns/p" }], edges: [{ from: "res:Service/ns/web", to: hub, type: "exposes" }, { from: hub, to: "res:Pod/ns/p", type: "manages" }] });
    const x = (id: string) => map.boxes.get(id)?.x ?? -1;
    expect(x("res:Service/ns/web")).toBeLessThan(x(hub));
    expect(x(hub)).toBeLessThan(x("res:Pod/ns/p"));
    expect(map.center).toBe(hub);
  });
});

describe("the Focus chain's Pods", () => {
  const dep = "res:Deployment/shop/web";
  const pod = (name: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => ({ id: `res:Pod/shop/${name}`, type: "resource", kind: "Pod", name, namespace: "shop", broken: 0, parent: dep, ...extra });
  const chain = (pods: KubernetesTopologyCard[], more = 0): KubernetesTopologyView => {
    const cards: KubernetesTopologyCard[] = [
      { id: dep, type: "resource", kind: "Deployment", name: "web", broken: 0 },
      { id: "res:Service/shop/web", type: "resource", kind: "Service", name: "web", broken: 0 },
      ...pods,
      ...(more ? [{ id: "more:Deployment/shop/web/Pod", type: "more" as const, kind: "Pod", name: "", broken: 0, count: more, parent: dep }] : []),
    ];
    const edges: KubernetesTopologyEdge[] = [e("res:Service/shop/web", dep, "exposes"), ...cards.filter((c) => c.parent).map((c) => e(dep, c.id, "owns"))];
    return { level: "focus", ref: "Deployment/shop/web", cards, edges };
  };
  /** Lay out a view as the map does: Pods by their places, then back to Pods. */
  const lay = (v: KubernetesTopologyView, before: Slots) => {
    const slots = assignSlots(v, dep, before);
    return { slots, layout: unplaceLayout(layoutView(input(placeView(v, slots))), slots) };
  };

  it("draws a new Pod where the one it replaced stood, and moves no other card, on a refresh", () => {
    const first = lay(chain([pod("web-a"), pod("web-b"), pod("web-c")]), new Map());
    const second = lay(chain([pod("web-a"), pod("web-d"), pod("web-c")]), first.slots);
    expect(second.layout.boxes.get("res:Pod/shop/web-d")).toEqual({ ...first.layout.boxes.get("res:Pod/shop/web-b"), id: "res:Pod/shop/web-d" });
    for (const id of [dep, "res:Service/shop/web", "res:Pod/shop/web-a", "res:Pod/shop/web-c"]) expect(second.layout.boxes.get(id), id).toEqual(first.layout.boxes.get(id));
    expect(second.layout.boxes.has("res:Pod/shop/web-b")).toBe(false);
    // The same places give the same layout input, so the map is not even laid out again.
    expect(layoutSignature(placeView(chain([pod("web-a"), pod("web-d"), pod("web-c")]), second.slots))).toBe(layoutSignature(placeView(chain([pod("web-a"), pod("web-b"), pod("web-c")]), first.slots)));
    // Each line still runs to its own Pod.
    expect(second.layout.edges.some((l) => l.to === "res:Pod/shop/web-d" || l.from === "res:Pod/shop/web-d")).toBe(true);
  });

  it("gives new Pods the first free places, broken first, and the more card the last", () => {
    const slots = assignSlots(chain([pod("web-a"), pod("web-b", { broken: 1 })], 3), dep, new Map());
    expect(slots.get("res:Pod/shop/web-b")).toBe(slotId(dep, 0));
    expect(slots.get("res:Pod/shop/web-a")).toBe(slotId(dep, 1));
    expect([...slots.values()].sort().at(-1)).toBe(slots.get("more:Deployment/shop/web/Pod"));
    // A Pod that moves under another owner starts again there.
    const rs = "res:ReplicaSet/shop/web-x";
    const under: KubernetesTopologyView = {
      level: "focus",
      ref: "Deployment/shop/web",
      cards: [{ id: dep, type: "resource", kind: "Deployment", name: "web", broken: 0 }, { id: rs, type: "resource", kind: "ReplicaSet", name: "web-x", broken: 0 }, pod("web-a", { parent: rs })],
      edges: [e(dep, rs, "owns"), e(rs, "res:Pod/shop/web-a", "owns")],
    };
    expect(assignSlots(under, dep, slots).get("res:Pod/shop/web-a")).toBe(slotId(rs, 0));
  });

  it("never places the focused Pod in its owner's grid, so it is drawn once, as the hub", () => {
    const focused = pod("web-a");
    const v: KubernetesTopologyView = { level: "focus", ref: "Pod/shop/web-a", cards: [{ id: dep, type: "resource", kind: "Deployment", name: "web", broken: 0 }, focused], edges: [e(dep, focused.id, "owns")] };
    const slots = assignSlots(v, focused.id, new Map());
    expect(slots.size).toBe(0);
    const layout = layoutView(input(placeView(v, slots)));
    expect([...layout.boxes.keys()].filter((id) => id === focused.id)).toHaveLength(1);
    expect(layout.center).toBe(focused.id);
  });

  it(`frames ${POD_FRAME_FROM} or more Pods of one owner in a grid with one line to the frame, and draws fewer one line each`, () => {
    const few = lay(chain([pod("web-a"), pod("web-b"), pod("web-c")]), new Map()).layout;
    expect(few.frames).toEqual([]);
    expect(few.edges.filter((l) => l.from === dep || l.to === dep)).toHaveLength(4);

    const pods = Array.from({ length: 30 }, (_, i) => pod(`web-${String(i).padStart(2, "0")}`));
    const { layout } = lay(chain(pods, 3), new Map());
    expect(layout.frames).toHaveLength(1);
    const frame = layout.frames[0];
    expect(frame.title).toBe("Pods");
    // One owns line to the frame, none to each Pod.
    expect(layout.edges.filter((l) => l.kind === "owns").map((l) => [l.from, l.to].sort().join(" "))).toEqual([[dep, frame.id].sort().join(" ")]);
    // Every Pod and the more card sit inside the frame, four to a row, the more card last.
    const inside = [...pods.map((p) => p.id), "more:Deployment/shop/web/Pod"].map((id) => layout.boxes.get(id)!);
    for (const b of inside) {
      expect(b.x).toBeGreaterThanOrEqual(frame.x);
      expect(b.y).toBeGreaterThan(frame.y);
      expect(b.x + b.w).toBeLessThanOrEqual(frame.x + frame.w);
      expect(b.y + b.h).toBeLessThanOrEqual(frame.y + frame.h);
    }
    expect(new Set(inside.map((b) => b.x)).size).toBe(4);
    const more = layout.boxes.get("more:Deployment/shop/web/Pod")!;
    expect(inside.every((b) => b.y < more.y || (b.y === more.y && b.x <= more.x))).toBe(true);
    expect(layout.boxes.has(frame.id)).toBe(false);
  });
});
