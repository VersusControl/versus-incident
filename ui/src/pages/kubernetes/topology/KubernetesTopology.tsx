import { lazy, Suspense } from "react";
import { SkCard } from "@/components/Skeleton";
import type { KubernetesResource } from "@/lib/api";
import { loadLazyModule } from "@/lib/lazyModule";
import type { WorkloadsFilter } from "./KubernetesTopologyPage";

// The Topology tab, loaded on first open: the map library and its layout
// engine stay out of the chunk every other Kubernetes view loads.

const Page = lazy(() => loadLazyModule(() => import("./KubernetesTopologyPage"), "KubernetesTopologyPage").then((m) => ({ default: m.KubernetesTopologyPage })));

export function KubernetesTopology({ onSelectResource, onOpenWorkloads }: { onSelectResource?: (resource: KubernetesResource) => void; onOpenWorkloads?: (filter: WorkloadsFilter) => void }) {
  return (
    <Suspense fallback={<SkCard lines={8} />}>
      <Page onSelectResource={onSelectResource} onOpenWorkloads={onOpenWorkloads} />
    </Suspense>
  );
}
