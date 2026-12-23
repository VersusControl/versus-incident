export type KubernetesExplorerTab =
  | "overview"
  | "issues"
  | "timeline"
  | "topology"
  | "resources"
  | "nodes"
  | "releases"
  | "gitops"
  | "traffic"
  | "agent"
  | "settings";

/**
 * The explorer's tabs in keyboard order. An icon-only tab shows no label in
 * the rail: `name` is its accessible name and `label` its tooltip and its
 * name in the command palette.
 */
export const kubernetesExplorerTabs: Array<{ id: KubernetesExplorerTab; label: string; name?: string; iconOnly?: boolean }> = [
  { id: "overview", label: "Overview" },
  { id: "resources", label: "Workloads" },
  { id: "issues", label: "Issues" },
  { id: "timeline", label: "Timeline" },
  { id: "topology", label: "Topology" },
  { id: "nodes", label: "Nodes" },
  { id: "releases", label: "Helm" },
  { id: "gitops", label: "GitOps" },
  { id: "traffic", label: "Traffic" },
  { id: "agent", label: "Agent" },
  { id: "settings", label: "Settings", name: "Cluster settings", iconOnly: true },
];
