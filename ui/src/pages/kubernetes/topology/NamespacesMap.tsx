import { useCallback, type ReactNode } from "react";
import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { TopologyMap } from "./TopologyMap";

/** One card per readable namespace; lines are routes and services that cross namespaces. A card opens its apps. */
export function NamespacesMap({ view, onOpen, dimmed, summary }: { view: KubernetesTopologyView; onOpen: (namespace: string) => void; dimmed?: Set<string>; summary?: ReactNode }) {
  const action = useCallback(
    (c: KubernetesTopologyCard) => (c.type === "namespace" ? { verb: "open namespace", run: () => onOpen(c.namespace || c.name) } : null),
    [onOpen],
  );
  return <TopologyMap view={view} label="Namespaces map" fileName="kubernetes-namespaces" action={action} dimmed={dimmed} toolbarStart={summary} />;
}
