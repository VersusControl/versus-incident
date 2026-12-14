import { describe, expect, it } from "vitest";
import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { DEFAULT_KINDS, drawnResources, filterView, opensSomething, panelGroups, parseShown, resourceTotal, shownParam, unreadKinds, viewKindCounts, type ShownKinds } from "./kindFilter";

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
    const { view: out, disabled } = filterView(v, ["Service"], hub.id);
    expect(out.cards.map((c) => c.id)).toEqual([hub.id, "res:Service/ns/web", "app:ns/web"]);
    expect(out.edges.map((e) => e.to)).toEqual(["res:Service/ns/web"]);
    expect([...disabled]).toEqual(["app:ns/web"]);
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

/** A Deployment focus with its chain: two live ReplicaSets with a Pod each, older revisions, more Pods, and a Pod the credential cannot list under another owner. */
function chainView(): KubernetesTopologyView {
  const dep = "res:Deployment/ns/web";
  const rsA = "res:ReplicaSet/ns/web-aaa";
  const rsB = "res:ReplicaSet/ns/web-bbb";
  const podA = "res:Pod/ns/web-aaa-1";
  const podB = "res:Pod/ns/web-bbb-1";
  const older = "older:Deployment/ns/web";
  const more = "more:Deployment/ns/web/Pod";
  return view(
    [
      res("Deployment", "web", { replicas: { ready: 2, desired: 2 } }),
      res("ReplicaSet", "web-aaa", { parent: dep }),
      res("ReplicaSet", "web-bbb", { parent: dep }),
      res("Pod", "web-aaa-1", { parent: rsA, status: "Running", restarts: 0 }),
      res("Pod", "web-bbb-1", { parent: rsB, status: "Running", restarts: 0 }),
      { id: older, type: "older_revisions", kind: "ReplicaSet", name: "", broken: 0, count: 8, parent: dep },
      { id: more, type: "more", kind: "Pod", name: "", broken: 0, count: 3, parent: dep },
    ],
    {
      level: "focus",
      ref: "Deployment/ns/web",
      edges: [
        { from: dep, to: rsA, type: "owns" },
        { from: dep, to: rsB, type: "owns" },
        { from: dep, to: older, type: "owns" },
        { from: dep, to: more, type: "owns" },
        { from: rsA, to: podA, type: "owns" },
        { from: rsB, to: podB, type: "owns" },
        { from: dep, to: podA, type: "owns", via: rsA },
        { from: dep, to: podB, type: "owns", via: rsB },
      ],
    },
  );
}

describe("the Focus chain follows the filters", () => {
  const dep = "res:Deployment/ns/web";
  const lines = (v: KubernetesTopologyView) => v.edges.map((e) => `${e.from}>${e.to}${e.via ? " via" : ""}`).sort();
  const ids = (v: KubernetesTopologyView) => v.cards.map((c) => c.id).sort();

  it("with ReplicaSet and Pod on, draws Deployment, ReplicaSets, Pods, and no line that skips a drawn ReplicaSet", () => {
    const out = filterView(chainView(), ["Deployment", "ReplicaSet", "Pod"], dep).view;
    expect(ids(out)).toEqual([dep, "more:Deployment/ns/web/Pod", "older:Deployment/ns/web", "res:Pod/ns/web-aaa-1", "res:Pod/ns/web-bbb-1", "res:ReplicaSet/ns/web-aaa", "res:ReplicaSet/ns/web-bbb"].sort());
    expect(lines(out)).toEqual([
      `${dep}>more:Deployment/ns/web/Pod`,
      `${dep}>older:Deployment/ns/web`,
      `${dep}>res:ReplicaSet/ns/web-aaa`,
      `${dep}>res:ReplicaSet/ns/web-bbb`,
      "res:ReplicaSet/ns/web-aaa>res:Pod/ns/web-aaa-1",
      "res:ReplicaSet/ns/web-bbb>res:Pod/ns/web-bbb-1",
    ]);
  });

  it("with ReplicaSet off and Pod on, draws Deployment straight to its Pods, with no ReplicaSet or older revisions", () => {
    const out = filterView(chainView(), ["Deployment", "Pod"], dep).view;
    expect(ids(out)).toEqual([dep, "more:Deployment/ns/web/Pod", "res:Pod/ns/web-aaa-1", "res:Pod/ns/web-bbb-1"].sort());
    expect(lines(out)).toEqual([`${dep}>more:Deployment/ns/web/Pod`, `${dep}>res:Pod/ns/web-aaa-1 via`, `${dep}>res:Pod/ns/web-bbb-1 via`]);
  });

  it("with ReplicaSet on and Pod off, draws the ReplicaSets and older revisions and no Pod", () => {
    const out = filterView(chainView(), ["Deployment", "ReplicaSet"], dep).view;
    expect(ids(out)).toEqual([dep, "older:Deployment/ns/web", "res:ReplicaSet/ns/web-aaa", "res:ReplicaSet/ns/web-bbb"].sort());
    expect(lines(out)).toEqual([`${dep}>older:Deployment/ns/web`, `${dep}>res:ReplicaSet/ns/web-aaa`, `${dep}>res:ReplicaSet/ns/web-bbb`]);
  });

  it("with both off, draws the focused Deployment alone", () => {
    const out = filterView(chainView(), ["Deployment"], dep).view;
    expect(ids(out)).toEqual([dep]);
    expect(out.edges).toEqual([]);
    // The focus stays whatever its kind.
    expect(ids(filterView(chainView(), [], dep).view)).toEqual([dep]);
  });

  it("with every kind shown, still drops the lines that skip a drawn ReplicaSet", () => {
    const out = filterView(chainView(), null, dep).view;
    expect(lines(out).filter((l) => l.endsWith(" via"))).toEqual([]);
    expect(out.cards).toHaveLength(7);
  });

  it("counts what the folded chain cards stand for among the drawn resources", () => {
    expect(drawnResources(filterView(chainView(), ["Deployment", "ReplicaSet", "Pod"], dep).view)).toBe(1 + 2 + 2 + 8 + 3);
    expect(drawnResources(filterView(chainView(), ["Deployment", "Pod"], dep).view)).toBe(1 + 2 + 3);
    expect(viewKindCounts(chainView())).toEqual({ Deployment: 1, ReplicaSet: 10, Pod: 5 });
  });

  it("keeps a chain card for Pods the credential cannot list while Pod is shown, never another not-read card", () => {
    const v = chainView();
    const unread: KubernetesTopologyCard = { id: "notread:ns/Pod", type: "not_read", kind: "Pod", name: "Pod", reason: "forbidden", broken: 0 };
    const withUnread = { ...v, cards: [...v.cards, unread], edges: [...v.edges, { from: dep, to: unread.id, type: "owns" as const }] };
    expect(ids(filterView(withUnread, ["Deployment", "Pod"], dep).view)).toContain(unread.id);
    expect(ids(filterView(withUnread, ["Deployment"], dep).view)).not.toContain(unread.id);
  });

  it("counts and lists only the shared configuration of the shown kinds", () => {
    const shared: KubernetesTopologyCard = {
      id: "shared:ns",
      type: "shared_config",
      kind: "",
      name: "Shared config",
      broken: 0,
      count: 3,
      counts: { ConfigMap: 2, Secret: 1 },
      members: [
        { kind: "ConfigMap", name: "istio-ca-root-cert", ref: "ConfigMap/ns/istio-ca-root-cert" },
        { kind: "ConfigMap", name: "kube-root-ca.crt", ref: "ConfigMap/ns/kube-root-ca.crt" },
        { kind: "Secret", name: "pull", ref: "Secret/ns/pull" },
      ],
    };
    const out = filterView(view([shared]), ["ConfigMap"]).view.cards[0];
    expect(out.count).toBe(2);
    expect(out.counts).toEqual({ ConfigMap: 2 });
    expect(out.members?.map((m) => m.name)).toEqual(["istio-ca-root-cert", "kube-root-ca.crt"]);
    expect(drawnResources(filterView(view([shared]), ["ConfigMap"]).view)).toBe(2);
    expect(filterView(view([shared]), null).view.cards[0]).toBe(shared);
    expect(filterView(view([shared]), ["Secret"]).view.cards[0].count).toBe(1);
  });

  it("counts the shared configuration's line as the members the card shows, not every folded link", () => {
    const dep = "res:Deployment/ns/web";
    const shared: KubernetesTopologyCard = {
      id: "shared:ns",
      type: "shared_config",
      kind: "",
      name: "Shared config",
      broken: 0,
      count: 3,
      counts: { ConfigMap: 2, Secret: 1 },
      members: [
        { kind: "ConfigMap", name: "a", ref: "ConfigMap/ns/a" },
        { kind: "ConfigMap", name: "b", ref: "ConfigMap/ns/b" },
        { kind: "Secret", name: "c", ref: "Secret/ns/c" },
      ],
    };
    // The server bundles every link of the Deployment, its ReplicaSets and its Pods into the one line: 42.
    const v = view([res("Deployment", "web"), shared, res("Service", "web")], {
      level: "focus",
      ref: "Deployment/ns/web",
      edges: [
        { from: shared.id, to: dep, type: "configures", count: 42 },
        { from: "res:Service/ns/web", to: dep, type: "exposes", count: 4 },
      ],
    });
    const line = (shown: ShownKinds) => filterView(v, shown, dep).view.edges.find((e) => e.from === shared.id)?.count;
    expect(line(null)).toBe(3);
    expect(line(["Deployment", "ConfigMap"])).toBe(2);
    expect(line(["Deployment", "Secret"])).toBe(1);
    // Other lines keep the count the server sent.
    expect(filterView(v, null, dep).view.edges.find((e) => e.to === dep && e.from.startsWith("res:Service"))?.count).toBe(4);
  });

  it("hides shared configuration with its kinds, and draws a card listed twice once", () => {
    const shared: KubernetesTopologyCard = { id: "shared:ns", type: "shared_config", kind: "", name: "Shared config", broken: 0, count: 2, counts: { ConfigMap: 2 } };
    const v = chainView();
    const twice = { ...v, cards: [...v.cards, shared, v.cards[3]], edges: [...v.edges, { from: shared.id, to: dep, type: "configures" as const }] };
    expect(ids(filterView(twice, ["Deployment"], dep).view)).toEqual([dep]);
    const shown = filterView(twice, ["Deployment", "ConfigMap", "Pod"], dep).view;
    expect(shown.cards.filter((c) => c.id === "res:Pod/ns/web-aaa-1")).toHaveLength(1);
    expect(shown.cards.find((c) => c.id === shared.id)?.counts).toEqual({ ConfigMap: 2 });
  });
});

describe("a card is clickable only when the next level draws something", () => {
  const WORKLOADS = ["Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob"];
  /** The resource cards an app of one workload draws when opened, as the server sends them: Pods folded into the workload. */
  const appLevel = (kind: string): KubernetesTopologyView => view([res(kind, "w", { group: "w", collapsed: { count: 6, kinds: { Pod: 6 }, health: "ok" } })], { group: "w" });
  const appCard = (kind: string): KubernetesTopologyCard => ({ id: "app:ns/w", type: "group", name: "w", group: "w", broken: 0, counts: { [kind]: 1, Pod: 6 } });

  it("opens an app whose only workload kind is shown, and disables it while that kind is hidden, for each workload kind", () => {
    for (const kind of WORKLOADS) {
      for (const shown of [DEFAULT_KINDS.filter((k) => k !== kind), [...DEFAULT_KINDS.filter((k) => k !== kind), kind]] as ShownKinds[]) {
        const next = filterView(appLevel(kind), shown).view.cards.length > 0;
        expect(opensSomething(appCard(kind), shown), `${kind} ${String(shown)}`).toBe(next);
        expect(filterView(view([appCard(kind)]), shown).disabled.has("app:ns/w"), `${kind} ${String(shown)}`).toBe(!next);
      }
    }
  });

  it("disables an app holding only Pods of a hidden workload, though Pod is shown, as in the recording", () => {
    const guardduty: KubernetesTopologyCard = { id: "app:amazon-guardduty/aws-guardduty-agent", type: "group", name: "aws-guardduty-agent", group: "aws-guardduty-agent", broken: 0, counts: { DaemonSet: 1, Pod: 33 } };
    const { view: out, disabled } = filterView(view([guardduty]), DEFAULT_KINDS);
    expect(out.cards[0].counts).toEqual({ Pod: 33 });
    expect(disabled.has(guardduty.id)).toBe(true);
  });

  it("opens an app of bare Pods or a ReplicaSet with no workload above it by those kinds", () => {
    const bare: KubernetesTopologyCard = { id: "app:ns/debug", type: "group", name: "debug", broken: 0, counts: { Pod: 1 } };
    expect(opensSomething(bare, ["Pod"])).toBe(true);
    expect(opensSomething(bare, ["Deployment"])).toBe(false);
    const orphan: KubernetesTopologyCard = { ...bare, counts: { ReplicaSet: 1, Pod: 2 } };
    expect(opensSomething(orphan, ["Pod"])).toBe(false);
    expect(opensSomething(orphan, ["ReplicaSet"])).toBe(true);
  });

  it("disables a namespace whose apps would all be disabled, an empty one, and none with a shown entry point or workload", () => {
    const ns = (counts?: Record<string, number>): KubernetesTopologyCard => ({ id: "ns:x", type: "namespace", name: "x", broken: 0, counts });
    expect(opensSomething(ns({ DaemonSet: 1, Pod: 33 }), DEFAULT_KINDS)).toBe(false);
    expect(opensSomething(ns({ DaemonSet: 1, Pod: 33 }), [...DEFAULT_KINDS, "DaemonSet"])).toBe(true);
    expect(opensSomething(ns({ ConfigMap: 1 }), DEFAULT_KINDS)).toBe(false);
    expect(opensSomething(ns({ ConfigMap: 1 }), null)).toBe(true);
    expect(opensSomething(ns(), null)).toBe(false);
    expect(opensSomething(ns({ Ingress: 1, StatefulSet: 1, Pod: 2 }), DEFAULT_KINDS)).toBe(true);
    expect(opensSomething(ns({ Deployment: 2, Pod: 4 }), DEFAULT_KINDS)).toBe(true);
  });

  it("reads the server's count of next-level cards: a hidden DaemonSet beside a bare Pod opens, a DaemonSet alone does not, at both levels", () => {
    const mixed: KubernetesTopologyCard = { id: "app:ns/agent", type: "group", name: "agent", group: "agent", broken: 0, counts: { DaemonSet: 1, Pod: 34 }, unit_counts: { DaemonSet: 1, Pod: 1 } };
    const alone: KubernetesTopologyCard = { id: "app:ns/shipper", type: "group", name: "shipper", group: "shipper", broken: 0, counts: { DaemonSet: 1, Pod: 6 }, unit_counts: { DaemonSet: 1 } };
    expect(opensSomething(mixed, DEFAULT_KINDS)).toBe(true);
    expect(opensSomething(alone, DEFAULT_KINDS)).toBe(false);
    expect(opensSomething(alone, [...DEFAULT_KINDS, "DaemonSet"])).toBe(true);
    // A kind with no card at the next level opens nothing, though it is listed.
    expect(opensSomething({ ...alone, unit_counts: { DaemonSet: 1, Pod: 0 } }, ["Pod"])).toBe(false);
    const { disabled } = filterView(view([mixed, alone]), DEFAULT_KINDS);
    expect([...disabled]).toEqual([alone.id]);
    // The namespace's unit counts are its apps' together, so one bare Pod keeps it open.
    const ns = (unit_counts: Record<string, number>): KubernetesTopologyCard => ({ id: "ns:x", type: "namespace", name: "x", broken: 0, counts: { DaemonSet: 2, Pod: 40 }, unit_counts });
    expect(opensSomething(ns({ DaemonSet: 2, Pod: 1 }), DEFAULT_KINDS)).toBe(true);
    expect(opensSomething(ns({ DaemonSet: 2 }), DEFAULT_KINDS)).toBe(false);
    expect(filterView(view([ns({ DaemonSet: 2 })], { level: "namespaces" }), DEFAULT_KINDS).disabled.has("ns:x")).toBe(true);
  });

  it("always opens a resource card: Focus keeps its own resource whatever its kind", () => {
    const daemon = res("DaemonSet", "agent", { ref: "DaemonSet/ns/agent" });
    expect(opensSomething(daemon, DEFAULT_KINDS)).toBe(true);
    expect(filterView(view([daemon], { level: "focus", ref: "DaemonSet/ns/agent" }), DEFAULT_KINDS, daemon.id).view.cards).toHaveLength(1);
  });
});
