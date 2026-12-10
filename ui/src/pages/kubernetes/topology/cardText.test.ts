import { describe, expect, it } from "vitest";
import { Boxes, FileCode, KeyRound, Network } from "lucide-react";
import type { KubernetesTopologyCard } from "@/lib/kubernetesTopologyApi";
import { cardKind, countsLine, soleKind } from "./cardText";
import { cardIcon } from "./kindIcons";

const group = (extra: Partial<KubernetesTopologyCard>): KubernetesTopologyCard => ({ id: "app:fsap/x", type: "group", name: "x", namespace: "fsap", group: "x", broken: 0, ...extra });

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
    expect(text.split(" · ")).toEqual(["ReplicaSet 72", "Secret 56", "Pod 40"]);
  });
});
