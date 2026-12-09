import { useCallback, type ReactNode } from "react";
import clsx from "clsx";
import { resourceCardId, type KubernetesTopologyCard, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { TopologyMap } from "./TopologyMap";

export type Hops = 1 | 2 | 3;

function HopsSwitch({ hops, onHops }: { hops: Hops; onHops: (h: Hops) => void }) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <span aria-hidden="true">Hops</span>
      <span role="group" aria-label="Hops" className="inline-flex rounded-control border border-ink-500 bg-surface-raised p-0.5">
        {([1, 2, 3] as const).map((h) => (
          <button
            key={h}
            type="button"
            aria-pressed={h === hops}
            onClick={() => onHops(h)}
            className={clsx(
              "min-h-6 min-w-7 rounded px-2 text-xs font-medium focus:outline-none focus-visible:ring-2 focus-visible:ring-accent",
              h === hops ? "bg-accent-subtle text-ink-50" : "text-ink-200 hover:text-ink-100",
            )}
          >
            {h}
          </button>
        ))}
      </span>
    </span>
  );
}

/** One resource (`refId`, as `Kind/ns/name`) and what is up to three hops from it. A card opens its details in the drawer. */
export function FocusMap({
  view,
  refId,
  selected,
  onSelect,
  hops,
  onHops,
  drawerOpen,
  summary,
}: {
  view: KubernetesTopologyView;
  refId: string;
  selected: string | null;
  onSelect: (id: string) => void;
  hops: Hops;
  onHops: (h: Hops) => void;
  drawerOpen: boolean;
  summary?: ReactNode;
}) {
  const action = useCallback((c: KubernetesTopologyCard) => (c.type === "resource" ? { verb: "details", run: () => onSelect(c.id) } : null), [onSelect]);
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
      toolbarStart={
        <>
          <HopsSwitch hops={hops} onHops={onHops} />
          {summary}
        </>
      }
    />
  );
}
