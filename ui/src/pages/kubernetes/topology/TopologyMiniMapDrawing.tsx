import { useMemo } from "react";
import clsx from "clsx";
import { fitText } from "@/components/topology/exportMap";
import type { KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { cardHealth, cardName, healthDot } from "./cardText";
import { layoutSignature, layoutView, type LayoutInput } from "./kubernetesLayout";
import { kubernetesLineStyle } from "./lineStyles";

// The namespaces map drawn small and still: the same layout as the Topology
// tab, as plain SVG, so the Overview never loads the interactive map.

const NAME_PX = 30;
const PAD = 18;

export default function TopologyMiniMapDrawing({ view }: { view: KubernetesTopologyView }) {
  const signature = layoutSignature(view);
  const layout = useMemo(() => layoutView(JSON.parse(signature) as LayoutInput), [signature]);
  const byId = useMemo(() => new Map(view.cards.map((c) => [c.id, c])), [view.cards]);
  return (
    <svg viewBox={`0 0 ${layout.width} ${layout.height}`} preserveAspectRatio="xMidYMid meet" className="h-full w-full" aria-hidden="true" data-mini-map-drawing>
      {layout.edges.map((e) => {
        const s = kubernetesLineStyle(e);
        return <path key={e.key} d={e.path} fill="none" stroke="currentColor" strokeWidth={s.thin ? 2 : 3} strokeDasharray={s.dash} className={clsx("text-ink-400", s.tone === "muted" && "opacity-50")} data-mini-line={e.kind} />;
      })}
      {[...layout.boxes.values()].map((b) => {
        const c = byId.get(b.id);
        if (!c) return null;
        const dot = healthDot(cardHealth(c));
        return (
          <g key={b.id} data-mini-card={b.id}>
            <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={10} className={c.type === "not_read" ? "fill-surface stroke-ink-400" : "fill-surface-raised stroke-ink-500"} strokeWidth={2} strokeDasharray={c.type === "not_read" ? "8 6" : undefined} />
            {dot && <circle cx={b.x + b.w - PAD} cy={b.y + PAD} r={8} className={dot === "critical" ? "fill-sev-critical" : "fill-sev-warn"} />}
            <text x={b.x + PAD} y={b.y + b.h / 2 + NAME_PX / 3} fontSize={NAME_PX} fontWeight={600} className="fill-ink-100">
              {fitText(cardName(c), b.w - PAD * 2 - (dot ? 20 : 0), NAME_PX)}
            </text>
          </g>
        );
      })}
    </svg>
  );
}
