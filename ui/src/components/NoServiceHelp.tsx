import { Link } from "react-router-dom";
import { facetParam } from "@/lib/listFilters";
import { usePermission } from "@/lib/usePermission";
import { unnamedService } from "@/lib/serviceNames";

/** What the traces of an admin's own search query are. */
export function TraceQueryHelp() {
  return (
    <p className="max-w-2xl text-xs text-ink-300">
      These traces match the search query set on a traces source, so they can come from several services.
    </p>
  );
}

/** What "No service found" holds, and how to move its log lines to a service. */
export function NoServiceHelp() {
  const canManage = usePermission("runtime:manage");
  return (
    <div className="max-w-2xl space-y-1.5 text-xs text-ink-300">
      <p>The agent found no service name in these log lines, so it keeps them together here.</p>
      <p>
        <Link className="link" to={`/agent/logs?${new URLSearchParams({ [facetParam("service")]: unnamedService })}`}>See their patterns in Logs</Link>
        {canManage && ". To move some to a service, select them there and choose Assign to service."}
      </p>
      {canManage && (
        <p>
          To have the agent name the service itself, add a pattern that matches these lines to <code className="font-mono text-ink-200">agent.service_patterns</code> in config.yaml, then restart Versus.
        </p>
      )}
    </div>
  );
}
