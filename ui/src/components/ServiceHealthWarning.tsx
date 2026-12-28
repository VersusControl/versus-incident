import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { CoverageMarker } from "@/components/CoverageMarker";
import { healthGaps } from "@/lib/serviceHealthPresentation";
import { isServiceHealthAccessDenied, serviceHealthKeys } from "@/lib/useServiceHealth";

const SOURCES_DOCS = "https://docs.versusincident.com/#/agent/data-sources?id=add-a-source";

/** Why the Service Heatmap misses data, behind the page's warning icon. It shows what the heatmap read and never reads itself. */
export function ServiceHealthWarning() {
  const { data, error } = useQuery({ queryKey: serviceHealthKeys.snapshot, queryFn: api.getServiceHealth, enabled: false });
  if (!data || isServiceHealthAccessDenied(error)) return null;
  return <CoverageMarker
    regionLabel="Service Heatmap data details"
    listLabel="Why data is incomplete"
    reasons={healthGaps(data).map((gap) => <div key={gap.text} className="max-w-sm space-y-1">
      <p>{gap.text}</p>
      {gap.readLess && <p>
        Set a shorter window in <Link className="text-link underline" to="/settings?section=service-health">Timing</Link>.
        {" "}If that isn't enough, narrow or turn off log sources in{" "}
        <a className="text-link underline" href={SOURCES_DOCS} target="_blank" rel="noreferrer"><code>agent_sources.yaml</code></a>.
      </p>}
    </div>)}
  />;
}
