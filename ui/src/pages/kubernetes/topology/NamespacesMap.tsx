import { useCallback, type ReactNode } from "react";
import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { TopologyMap } from "./TopologyMap";

/** One card per readable namespace; lines are routes and services that cross namespaces. A card opens its apps. */
export function NamespacesMap({ view, onOpen, disabled, summary, fitKey, settled }: { view: KubernetesTopologyView; onOpen: (namespace: string) => void; disabled?: Set<string>; summary?: ReactNode; fitKey?: string; settled?: boolean }) {
  const action = useCallback(
    (c: KubernetesTopologyCard) => (c.type === "namespace" ? { verb: "open namespace", run: () => onOpen(c.namespace || c.name) } : null),
    [onOpen],
  );
  return <TopologyMap view={view} label="Namespaces map" fileName="kubernetes-namespaces" action={action} disabled={disabled} toolbarStart={summary} fitKey={fitKey} settled={settled} />;
}
