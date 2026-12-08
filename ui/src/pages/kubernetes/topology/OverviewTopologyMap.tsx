import { Component, lazy, Suspense, useMemo, type ReactNode } from "react";
import { Network } from "lucide-react";
import { loadLazyModule } from "@/lib/lazyModule";
import { createKubernetesTopologyApi, type KubernetesTopologyQuery, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { miniMapView } from "./miniMapView";
import { useKubernetesCluster, useKubernetesQuery } from "@/lib/useKubernetesCluster";

// The Overview's small, read-only namespaces map. It shares the Topology
// tab's read (same query key), so opening the tab draws at once. Its height
// is fixed from the first render, whatever the read is doing, so nothing
// below it moves when the map arrives.

const HEIGHT = 176;
const NAMESPACES: KubernetesTopologyQuery = { level: "namespaces" };
const OPEN = "Open the map";

const Drawing = lazy(() => loadLazyModule(() => import("./TopologyMiniMapDrawing"), "TopologyMiniMapDrawing"));

function Reserved() {
  return <span aria-hidden="true" className="block h-full w-full animate-pulse rounded-control bg-ink-600/30" />;
}

function OpenLabel() {
  return (
    <span className="inline-flex items-center gap-2">
      <Network size={14} />
      {OPEN}
    </span>
  );
}

function OpenButton({ onOpen }: { onOpen: () => void }) {
  return (
    <button
      type="button"
      onClick={onOpen}
      aria-label={OPEN}
      className="absolute inset-0 rounded-control border border-transparent hover:border-accent/60 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
      data-mini-map-open
    />
  );
}

/** The map is an optional picture: whatever goes wrong drawing it, the Overview keeps a plain way into the Topology tab. */
class MiniMapBoundary extends Component<{ onOpen: () => void; children: ReactNode }, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  componentDidCatch(error: unknown) {
    console.error("Topology mini-map failed to render", error);
  }

  render() {
    if (!this.state.failed) return this.props.children;
    return (
      <div className="relative min-w-0" style={{ height: HEIGHT }} data-mini-map>
        <div aria-hidden="true" className="flex h-full w-full items-center justify-center rounded-control border border-ink-500/40 bg-surface p-2 text-xs text-ink-200">
          <OpenLabel />
        </div>
        <OpenButton onOpen={this.props.onOpen} />
      </div>
    );
  }
}

export function OverviewTopologyMap({ onOpen }: { onOpen: () => void }) {
  return (
    <MiniMapBoundary onOpen={onOpen}>
      <MiniMap onOpen={onOpen} />
    </MiniMapBoundary>
  );
}

function MiniMap({ onOpen }: { onOpen: () => void }) {
  const { cluster } = useKubernetesCluster();
  const client = useMemo(() => createKubernetesTopologyApi(cluster), [cluster]);
  const topology = useKubernetesQuery<KubernetesTopologyView>(
    { queryKey: ["kubernetes-topology", NAMESPACES], queryFn: ({ signal }) => client.topology(NAMESPACES, signal), retry: false },
    undefined,
    () => true,
  );
  const view = topology.data;
  // An answer without cards (or without edges) is drawn as far as it goes:
  // no cards is no picture, never a failure of the Overview.
  const drawable = useMemo(() => {
    const cards = Array.isArray(view?.cards) ? view.cards : [];
    return view && cards.length > 0 ? miniMapView({ ...view, cards, edges: Array.isArray(view.edges) ? view.edges : [] }) : null;
  }, [view]);
  const settled = Boolean(view) || topology.isError;
  return (
    <div className="relative min-w-0" style={{ height: HEIGHT }} data-mini-map aria-busy={!settled || undefined}>
      {!settled ? (
        <Reserved />
      ) : (
        <>
          {/* The picture holds namespace names, so it sits under the button rather than inside it: the button's name then never has to repeat them. */}
          <div aria-hidden="true" className="relative flex h-full w-full items-center justify-center rounded-control border border-ink-500/40 bg-surface p-2 text-xs text-ink-200">
            {drawable && drawable.more > 0 && (
              <span className="absolute bottom-1.5 right-2 tabular-nums" data-mini-more>
                +{drawable.more.toLocaleString()}
              </span>
            )}
            {drawable ? (
              <Suspense fallback={<Reserved />}>
                <Drawing view={drawable.view} />
              </Suspense>
            ) : (
              <OpenLabel />
            )}
          </div>
          <OpenButton onOpen={onOpen} />
        </>
      )}
    </div>
  );
}
