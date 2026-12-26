import { describe, expect, it } from "vitest";
import { Boxes, FileCode, KeyRound, Network } from "lucide-react";
import { Box, Copy } from "lucide-react";
import type { KubernetesTopologyCard, KubernetesTopologyEdge } from "@/lib/kubernetesTopologyApi";
import { cardKind, cardName, cardSubtitle, chainOwners, countsLine, healthText, isMutedCard, replicaText, shortName, soleKind } from "./cardText";
import { cardIcon } from "./kindIcons";

const group = (extra: Partial<KubernetesTopologyCard>): KubernetesTopologyCard => ({ id: "app:fsap/x", type: "group", name: "x", namespace: "fsap", group: "x", broken: 0, ...extra });

describe("health", () => {
  it("is named in words", () => {
    expect(["ok", "warning", "critical", undefined].map(healthText)).toEqual(["Healthy", "Warning", "Critical", ""]);
  });
});

describe("group card kind", () => {
  it("calls configuration several apps share Shared config, with its own kind's icon", () => {
    const configMap = group({ name: "kube-root-ca.crt", key_source: "self", counts: { ConfigMap: 1 } });
    const secret = group({ name: "fsap-kong-gw-v2-rds-cred", key_source: "self", counts: { Secret: 1 } });
    expect(cardKind(configMap)).toBe("Shared config");
    expect(cardKind(secret)).toBe("Shared config");
    expect(cardIcon(configMap)).toBe(FileCode);
    expect(cardIcon(secret)).toBe(KeyRound);
  });

  it("names a card keyed by one resource of another kind by that kind", () => {
    const service = group({ key_source: "self", counts: { Service: 1 } });
    expect(soleKind(service)).toBe("Service");
    expect(cardKind(service)).toBe("Service");
    expect(cardIcon(service)).toBe(Network);
  });

  it("keeps App for a labelled app, even one holding a single kind", () => {
    for (const card of [group({ key_source: "part-of", counts: { Secret: 1 } }), group({ key_source: "self", counts: { Deployment: 1, Pod: 3 } }), group({ key_source: "owner", counts: { Deployment: 1 } })]) {
      expect(cardKind(card)).toBe("App");
      expect(cardIcon(card)).toBe(Boxes);
    }
  });
});

describe("counts line", () => {
  it("keeps each kind with its number, so a wrap never splits them", () => {
    const text = countsLine({ ReplicaSet: 72, Secret: 56, Pod: 40 });
    expect(text.split(", ")).toEqual(["ReplicaSet 72", "Secret 56", "Pod 40"]);
  });
});

const res = (kind: string, name: string, extra: Partial<KubernetesTopologyCard> = {}): KubernetesTopologyCard => ({ id: `res:${kind}/shop/${name}`, type: "resource", kind, name, namespace: "shop", broken: 0, ...extra });

describe("workload card text", () => {
  it("reads each workload's ready and desired replicas after its kind, short when fewer are ready", () => {
    expect(cardSubtitle(res("Deployment", "web", { replicas: { ready: 3, desired: 3 } }))).toBe("Deployment, 3/3 ready");
    expect(cardSubtitle(res("StatefulSet", "db", { replicas: { ready: 1, desired: 3 } }))).toBe("StatefulSet, 1/3 ready");
    expect(cardSubtitle(res("DaemonSet", "agent", { replicas: { ready: 33, desired: 33 } }))).toBe("DaemonSet, 33/33 ready");
    expect(cardSubtitle(res("ReplicaSet", "web-7d9f6c8b5", { replicas: { ready: 2, desired: 2 } }))).toBe("ReplicaSet, 2/2 ready");
    expect(replicaText(res("Deployment", "web", { replicas: { ready: 2, desired: 3 } }))).toEqual({ text: "2/3 ready", alert: true });
    expect(replicaText(res("Deployment", "web", { replicas: { ready: 3, desired: 3 } }))?.alert).toBe(false);
    // Folded counts no longer stand in for replica health.
    expect(cardSubtitle(res("Deployment", "web", { replicas: { ready: 1, desired: 1 }, collapsed: { count: 3, kinds: { ReplicaSet: 2, Pod: 1 }, health: "ok" } }))).toBe("Deployment, 1/1 ready");
  });

  it("reads a replica count the answer leaves out as 0", () => {
    expect(cardSubtitle(res("Deployment", "web"))).toBe("Deployment, 0/0 ready");
    expect(replicaText(res("Deployment", "web", { replicas: { ready: 0, desired: 2 } }))).toEqual({ text: "0/2 ready", alert: true });
    expect(replicaText(res("Service", "web"))).toBeNull();
    expect(replicaText({ id: "app:shop/web", type: "group", name: "web", broken: 0 })).toBeNull();
  });

  it("reads a Pod's state and restarts, one restart singular, none as 0", () => {
    expect(cardSubtitle(res("Pod", "web-1", { status: "Running", restarts: 0 }))).toBe("Pod, Running, 0 restarts");
    expect(cardSubtitle(res("Pod", "web-1", { status: "Running", restarts: 1 }))).toBe("Pod, Running, 1 restart");
    expect(cardSubtitle(res("Pod", "web-1", { status: "CrashLoopBackOff", restarts: 14 }))).toBe("Pod, CrashLoopBackOff, 14 restarts");
    expect(cardSubtitle(res("Pod", "web-1"))).toBe("Pod, 0 restarts");
  });
});

describe("Job card text", () => {
  it("reads succeeded of completions as done, and is red only once Pods have failed, never while it runs", () => {
    expect(cardSubtitle(res("Job", "nightly", { replicas: { ready: 1, desired: 1, failed: 0 } }))).toBe("Job, 1/1 done");
    expect(replicaText(res("Job", "nightly", { replicas: { ready: 0, desired: 1, failed: 0 } }))).toEqual({ text: "0/1 done", alert: false });
    expect(replicaText(res("Job", "nightly", { replicas: { ready: 0, desired: 1 } }))?.alert).toBe(false);
    expect(replicaText(res("Job", "nightly", { replicas: { ready: 0, desired: 1, failed: 2 } }))).toEqual({ text: "0/1 done", alert: true });
    expect(replicaText(res("Job", "nightly", { replicas: { ready: 1, desired: 1, failed: 1 } }))?.alert).toBe(true);
  });

  it("reads a Job with no completions as how many succeeded", () => {
    expect(cardSubtitle(res("Job", "queue", { replicas: { ready: 3, desired: 0, failed: 0 } }))).toBe("Job, 3 done");
    expect(cardSubtitle(res("Job", "queue"))).toBe("Job, 0 done");
  });
});

describe("chain card names", () => {
  const dep = res("Deployment", "core-account-service");
  const rs = res("ReplicaSet", "core-account-service-7d9f6c8b5", { parent: dep.id });
  const pod = res("Pod", "core-account-service-7d9f6c8b5-x2k4p", { parent: rs.id });
  const edges: KubernetesTopologyEdge[] = [
    { from: dep.id, to: rs.id, type: "owns" },
    { from: rs.id, to: pod.id, type: "owns" },
    { from: dep.id, to: pod.id, type: "owns", via: rs.id },
  ];
  const view = { cards: [dep, rs, pod], edges };
  const byId = new Map(view.cards.map((c) => [c.id, c]));

  it("names a Pod and a ReplicaSet by the part after their workload's name, and keeps the whole name for the rest", () => {
    const owners = chainOwners(view);
    expect(shortName(pod, owners, byId)).toBe("7d9f6c8b5-x2k4p");
    expect(shortName(rs, owners, byId)).toBe("7d9f6c8b5");
    expect(shortName(dep, owners, byId)).toBe("core-account-service");
    // The whole name stays the card's name, for the tooltip and the drawer.
    expect(cardName(pod)).toBe("core-account-service-7d9f6c8b5-x2k4p");
  });

  it("finds the workload through a ReplicaSet hidden by the filter, and from a parent the answer only names", () => {
    const hidden = { cards: [dep, pod], edges: [edges[2]] };
    expect(shortName(pod, chainOwners(hidden), new Map(hidden.cards.map((c) => [c.id, c])))).toBe("7d9f6c8b5-x2k4p");
    const daemon = res("Pod", "node-agent-2b7kq", { parent: "res:DaemonSet/monitoring/node-agent" });
    expect(shortName(daemon, chainOwners({ cards: [daemon], edges: [] }), new Map())).toBe("2b7kq");
  });

  it("keeps the whole name when no owner's name starts it, or the owner only shares a prefix", () => {
    const api = res("Deployment", "api");
    const stray = res("Pod", "api-gateway-5c6d", { parent: res("Deployment", "api-gateway").id });
    const owners = chainOwners({ cards: [api, stray], edges: [] });
    expect(shortName(stray, owners, new Map([[api.id, api]]))).toBe("5c6d");
    const bare = res("Pod", "debug");
    expect(shortName(bare, chainOwners({ cards: [bare], edges: [] }), new Map())).toBe("debug");
  });

  it("names the folded chain cards by what they stand for, muted", () => {
    const older: KubernetesTopologyCard = { id: `older:${dep.id.slice(4)}`, type: "older_revisions", kind: "ReplicaSet", name: "", broken: 0, count: 8, parent: dep.id };
    const more: KubernetesTopologyCard = { id: `more:${dep.id.slice(4)}/Pod`, type: "more", kind: "Pod", name: "", broken: 0, count: 3, parent: dep.id };
    const shared: KubernetesTopologyCard = { id: "shared:shop", type: "shared_config", kind: "", name: "Shared config", broken: 0, count: 2, counts: { ConfigMap: 2 } };
    expect([cardName(older), cardSubtitle(older)]).toEqual(["8 older revisions", "ReplicaSet, 0 replicas"]);
    expect([cardName(more), cardSubtitle(more)]).toEqual(["+3 more Pods", ""]);
    expect(cardName({ ...more, kind: "Job", count: 1 })).toBe("+1 more Job");
    expect([cardName(shared), cardSubtitle(shared), cardKind(shared)]).toEqual(["Shared config (2)", "ConfigMap\u00a02", "Shared config"]);
    for (const c of [older, more, shared]) expect(isMutedCard(c)).toBe(true);
    expect(isMutedCard(dep)).toBe(false);
    expect([cardIcon(older), cardIcon(more), cardIcon(shared)]).toEqual([Copy, Box, FileCode]);
  });
});
