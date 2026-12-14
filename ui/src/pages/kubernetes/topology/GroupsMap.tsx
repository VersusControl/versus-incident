import { useCallback, type ReactNode } from "react";
import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { cardKind } from "./cardText";
import { TopologyMap } from "./TopologyMap";

/**
 * The apps inside one namespace, with entry points (Ingress, Gateway,
 * HTTPRoute) as cards of their own; or, with an app open, its resources.
 * An app card opens the app; a resource card focuses on it.
 */
export function GroupsMap({
  view,
  onOpenGroup,
  onFocus,
  disabled,
  summary,
  fitKey,
  settled,
}: {
  view: KubernetesTopologyView;
  onOpenGroup: (group: string) => void;
  onFocus: (ref: string) => void;
  disabled?: Set<string>;
  summary?: ReactNode;
  fitKey?: string;
  settled?: boolean;
}) {
  const action = useCallback(
    (c: KubernetesTopologyCard) => {
      if (c.type === "group") return { verb: `open ${cardKind(c).toLowerCase()}`, run: () => onOpenGroup(c.group || c.name) };
      if (c.type === "resource" && c.ref) {
        const ref = c.ref;
        return { verb: "focus", run: () => onFocus(ref) };
      }
      return null;
    },
    [onOpenGroup, onFocus],
  );
  const name = `kubernetes-${view.namespace ?? "namespace"}${view.group ? `-${view.group.replace(/^~/, "")}` : ""}`;
  return <TopologyMap view={view} label={view.group ? `App ${view.group} map` : `Namespace ${view.namespace ?? ""} map`} fileName={name} action={action} disabled={disabled} toolbarStart={summary} fitKey={fitKey} settled={settled} />;
}
