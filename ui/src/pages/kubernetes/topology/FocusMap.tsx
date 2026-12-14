import { useCallback, type ReactNode } from "react";
import { resourceCardId, type KubernetesTopologyCard, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { TopologyMap } from "./TopologyMap";

/**
 * One resource (`refId`, as `Kind/ns/name`), what it links to directly, and
 * the chain of what it owns. A resource card or the shared config card opens
 * its details in the drawer; the "+N more" card opens the Workloads list
 * (`onMore`); the older revisions card and cards not read do nothing.
 */
export function FocusMap({
  view,
  refId,
  selected,
  onSelect,
  onMore,
  drawerOpen,
  summary,
  fitKey,
  settled,
}: {
  view: KubernetesTopologyView;
  refId: string;
  selected: string | null;
  onSelect: (id: string) => void;
  onMore?: (c: KubernetesTopologyCard) => void;
  drawerOpen: boolean;
  summary?: ReactNode;
  fitKey?: string;
  settled?: boolean;
}) {
  const action = useCallback(
    (c: KubernetesTopologyCard) => {
      if (c.type === "resource" || c.type === "shared_config") return { verb: "details", run: () => onSelect(c.id) };
      if (c.type === "more" && onMore) return { verb: "open in Workloads", run: () => onMore(c) };
      return null;
    },
    [onSelect, onMore],
  );
  const hub = resourceCardId(refId);
  const focus = view.cards.find((c) => c.id === hub);
  return (
    <TopologyMap
      view={view}
      label={`${focus?.name ?? "Resource"} and what it connects to`}
      fileName={`kubernetes-${focus?.name ?? "resource"}`}
      action={action}
      active={selected}
      hub={hub}
      drawerOpen={drawerOpen}
      toolbarStart={summary}
      fitKey={fitKey}
      settled={settled}
    />
  );
}
