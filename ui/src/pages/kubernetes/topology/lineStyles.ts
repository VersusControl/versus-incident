import type { LegendKey } from "@/components/topology/Canvas";
import type { LineStyle, MapEdge } from "@/components/topology/viewport";
import type { KubernetesTopologyLinkType } from "@/lib/kubernetesTopologyApi";

// How a Kubernetes link is drawn. Where traffic goes is a solid line, who
// owns what a thin one, what configures a workload a dashed one, and a link
// to a kind this identity cannot read is dashed and faint.

export type LineFamily = "traffic" | "owns" | "config" | "unread";

const FAMILY: Record<KubernetesTopologyLinkType, Exclude<LineFamily, "unread">> = {
  "routes-to": "traffic",
  exposes: "traffic",
  manages: "owns",
  scales: "owns",
  owns: "owns",
  configures: "config",
  uses: "config",
};

export function lineFamily(type: KubernetesTopologyLinkType, notRead = false): LineFamily {
  return notRead ? "unread" : (FAMILY[type] ?? "config");
}

/** One line bundling several families is drawn as the strongest: traffic, then config, then owns; unread only when every link is. */
export function strongestFamily(families: LineFamily[]): LineFamily {
  for (const f of ["traffic", "config", "owns"] as const) if (families.includes(f)) return f;
  return "unread";
}

const STYLES: Record<LineFamily, LineStyle> = {
  traffic: { tone: "plain", name: "traffic" },
  owns: { tone: "plain", thin: true, name: "owns" },
  config: { tone: "plain", dash: "6 4", name: "config" },
  unread: { tone: "muted", dash: "3 4", name: "not read" },
};

/** The kit's `lineStyle`: a line's `kind` is its family; one of many on a single card is drawn thin and faint. */
export function kubernetesLineStyle(edge: MapEdge & { crowded?: boolean }): LineStyle {
  const style = STYLES[edge.kind as LineFamily] ?? STYLES.config;
  return edge.crowded ? { ...style, thin: true, tone: "muted" } : style;
}

/** The line key's entries. Owns lines (a workload and what it runs) are thin and need no key. */
export const KUBERNETES_LEGEND: LegendKey[] = [
  { id: "traffic", label: "Traffic" },
  { id: "config", label: "Config", dash: "6 4" },
  { id: "unread", label: "Not read", dash: "3 4", muted: true },
  { id: "unread-card", label: "Not read", box: true },
];
