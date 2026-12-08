import { describe, expect, it } from "vitest";
import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { DEFAULT_KINDS, drawnResources, filterView, panelGroups, parseShown, resourceTotal, shownParam, unreadKinds, viewKindCounts } from "./kindFilter";

const view = (cards: KubernetesTopologyCard[], extra: Partial<KubernetesTopologyView> = {}): KubernetesTopologyView => ({ level: "groups", cards, edges: [], ...extra });
const res = (kind: string, name: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => ({ id: `res:${kind}/ns/${name}`, type: "resource", kind, name, broken: 0, ...extra });

describe("kind filter", () => {
  it("reads and writes the choice: default, every kind, none, or a list", () => {
    expect(parseShown(null)).toEqual(DEFAULT_KINDS);
    expect(parseShown("all")).toBeNull();
    expect(parseShown("none")).toEqual([]);
    expect(parseShown("Pod,ConfigMap,<bad>")).toEqual(["Pod", "ConfigMap"]);
    expect(parseShown("<bad>,1x")).toEqual(DEFAULT_KINDS);
    expect([null, [], ["Pod"]].map((s) => shownParam(s))).toEqual(["all", "none", "Pod"]);
  });

  it("counts kinds from the cards when the server sends no count, leaving out outside and unread cards", () => {
    const v = view([
      res("Deployment", "web", { collapsed: { count: 3, kinds: { Pod: 3 }, health: "ok" } }),
      res("Service", "billing", { external: true }),
      { id: "app:ns/a", type: "group", name: "a", broken: 0, counts: { ConfigMap: 2 } },
      { id: "notread:ns/Secret", type: "not_read", kind: "Secret", name: "Secret", broken: 0 },
    ]);
    expect(viewKindCounts(v)).toEqual({ Deployment: 1, Pod: 3, ConfigMap: 2 });
    expect(viewKindCounts({ ...v, kind_counts: { Pod: 9 } })).toEqual({ Pod: 9 });
  });

  it("names unreadable kinds from the server's list, else from the not-read entries without the inbound one", () => {
    expect(unreadKinds({ not_read_kinds: ["Secret"], not_read: [{ kind: "ConfigMap", reason: "x" }] })).toEqual(["Secret"]);
    expect(unreadKinds({ not_read: [{ kind: "Secret", reason: "x" }, { kind: "~other-namespaces", reason: "y" }] })).toEqual(["Secret"]);
  });

  it("lists Other only for kinds outside the three groups", () => {
    expect(panelGroups({ Pod: 1 }, []).map((g) => g.label)).toEqual(["Networking", "Workloads", "Configuration"]);
    expect(panelGroups({ Pod: 1, ServiceAccount: 2 }, ["Lease"]).at(-1)).toEqual({ label: "Other", kinds: ["Lease", "ServiceAccount"] });
  });

  it("totals the view without the kinds that cannot be read, and counts what drawn cards hold", () => {
    expect(resourceTotal({ Pod: 3, ConfigMap: 2, Secret: 4 }, ["Secret"])).toBe(5);
    const drawn = view([
      res("Deployment", "web", { collapsed: { count: 4, kinds: { ReplicaSet: 1, Pod: 3 }, health: "ok" } }),
      res("Service", "billing", { external: true }),
      { id: "ns:a", type: "namespace", name: "a", broken: 0, counts: { Pod: 2 } },
    ]);
    expect(drawnResources(drawn)).toBe(7);
  });

  it("drops resources of hidden kinds and their lines, keeps the focus resource, and fades containers holding none of the shown kinds", () => {
    const hub = res("ConfigMap", "hub");
    const v = view(
      [
        hub,
        res("ConfigMap", "other"),
        res("Service", "web"),
        { id: "app:ns/cfg", type: "group", name: "cfg", broken: 0, key_source: "self", counts: { ConfigMap: 1 } },
        { id: "app:ns/web", type: "group", name: "web", broken: 0, counts: { Secret: 1 } },
      ],
      { edges: [{ from: hub.id, to: "res:ConfigMap/ns/other", type: "uses" }, { from: hub.id, to: "res:Service/ns/web", type: "uses" }] },
    );
    const { view: out, dimmed } = filterView(v, ["Service"], hub.id);
    expect(out.cards.map((c) => c.id)).toEqual([hub.id, "res:Service/ns/web", "app:ns/web"]);
    expect(out.edges.map((e) => e.to)).toEqual(["res:Service/ns/web"]);
    expect([...dimmed]).toEqual(["app:ns/web"]);
    expect(filterView(v, null).view).toBe(v);
  });

  it("never keeps a card for a kind not read, with every kind shown too, but keeps the card for links from unreadable namespaces", () => {
    const hub = res("Deployment", "web");
    const v = view(
      [
        hub,
        { id: "notread:ns/Secret", type: "not_read", kind: "Secret", name: "Secret", broken: 0 },
        { id: "notread:ns/~other-namespaces", type: "not_read", kind: "", name: "Other namespaces", broken: 0 },
      ],
      { edges: [{ from: hub.id, to: "notread:ns/Secret", type: "uses" }, { from: "notread:ns/~other-namespaces", to: hub.id, type: "routes-to" }] },
    );
    for (const shown of [null, ["Deployment", "Secret"]]) {
      const out = filterView(v, shown).view;
      expect(out.cards.map((c) => c.id)).toEqual([hub.id, "notread:ns/~other-namespaces"]);
      expect(out.edges.map((e) => e.from)).toEqual(["notread:ns/~other-namespaces"]);
    }
  });
});
