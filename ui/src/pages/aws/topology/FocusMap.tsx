import { useCallback, useMemo } from "react";
import clsx from "clsx";
import { countText, nodeCount, resourceTypeWords, type TopologyLink, type TopologyNode } from "@/lib/awsEstate";
import { Canvas, Legend } from "./Canvas";
import { READABLE_ZOOM } from "./layout";
import type { CardInfo } from "./exportMap";
import { layoutFocus } from "./layout";
import { NodeShell } from "./MapNode";
import { nodeIcon } from "./nodeIcons";

// The Focus level: one resource in the middle, what points at it on its
// left and what it points at on its right, up to three hops away, across
// groups and accounts. The line style says how a link is known; what the
// reads cannot see is dashed.

function typeOf(n: TopologyNode): string {
  return n.kind === "account" ? "Account" : resourceTypeWords(n.type ?? "", n.service);
}

function NodeCard({
  n,
  root,
  selected,
  rootAccount,
  accountName,
  onSelect,
  cause,
}: {
  cause: boolean;
  n: TopologyNode;
  root: boolean;
  selected: boolean;
  rootAccount: string | undefined;
  accountName: (id: string) => string;
  onSelect: (id: string) => void;
}) {
  const type = typeOf(n);
  if (n.dangling || n.kind === "other") {
    const line = n.description || "not connected";
    return (
      <NodeShell
        icon={nodeIcon(n)}
        title={type || n.name}
        titleText={`${type || n.name}: ${line}`}
        subtitle={line}
        subtitleText={line}
        variant="not_connected"
        attrs={{ "data-node": n.id, "data-dangling": true }}
      />
    );
  }
  const notRead = (n.not_read?.length ?? 0) > 0 || n.health?.state === "not_read";
  const place = root
    ? [n.account && accountName(n.account), n.region].filter(Boolean).join(", ")
    : n.account && n.account !== rootAccount
      ? accountName(n.account)
      : "";
  const issues = nodeCount(n, "open_issues");
  const changed = nodeCount(n, "changes_24h");
  // A dot only for a problem: critical health or an Act-now issue in red, a warning in amber.
  const problem =
    n.health?.state === "critical" || n.top_issue?.tier === "act_now" ? "critical" : n.health?.state === "warning" || (issues.n ?? 0) > 0 ? "warn" : null;
  // Type, place and "not read", each its own part set apart by space; the tooltip joins them with commas.
  const parts = [type, place, notRead ? "not read" : ""].filter(Boolean);
  const line = (
    <span className="inline-flex flex-wrap gap-x-2" data-node-parts>
      {parts.map((p, i) => (
        <span key={i}>{p}</span>
      ))}
    </span>
  );
  return (
    <NodeShell
      as="button"
      onClick={() => onSelect(n.id)}
      pressed={selected}
      icon={nodeIcon(n)}
      title={n.name}
      titleText={`${type} ${n.name}`}
      tag={
        cause ? (
          <span className="shrink-0 rounded-full border border-sev-warn/60 bg-sev-warn/15 px-1.5 text-2xs leading-4 text-sev-warning-text">Likely cause</span>
        ) : undefined
      }
      subtitle={line}
      subtitleText={parts.join(", ")}
      dot={problem}
      dotLabel={`${countText(issues.n, issues.state)} open issues`}
      variant={notRead && !root ? "not_connected" : "default"}
      selected={root || selected}
      marked={cause || (changed.n ?? 0) > 0}
      className={clsx(root && "bg-accent-subtle/40")}
      attrs={{
        "data-node": n.id,
        "data-likely-cause": cause || undefined,
        "data-root": root || undefined,
        "data-changed": (changed.n ?? 0) > 0 || undefined,
      }}
    />
  );
}

export function FocusMap({
  nodes,
  links,
  refId,
  selected,
  onSelect,
  hops,
  onHops,
  accountName,
  drawerOpen = false,
}: {
  nodes: TopologyNode[];
  links: TopologyLink[];
  refId: string;
  selected: string | null;
  onSelect: (id: string) => void;
  hops: number;
  onHops: (h: 1 | 2 | 3) => void;
  accountName: (id: string) => string;
  /** The details drawer is open over the map's right side: the map's controls move clear of it. */
  drawerOpen?: boolean;
}) {
  const plan = useMemo(() => layoutFocus(nodes, links, refId), [nodes, links, refId]);
  const across = useMemo(() => layoutFocus(nodes, links, refId, "TB"), [nodes, links, refId]);
  const byId = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);
  const root = byId.get(refId);
  const kinds = new Set(links.map((e) => e.kind));
  const keys = ["configured"];
  if (kinds.has("may_access")) keys.push("may_access");
  if (kinds.has("inferred")) keys.push("inferred");
  if (plan.edges.some((e) => e.sides === "one")) keys.push("one");
  if (nodes.some((n) => n.dangling || n.kind === "other")) keys.push("not_connected");
  const hidden = nodes.reduce((sum, n) => sum + (n.hidden ?? 0), 0);
  // The nodes a likely cause changed, named by the issues on the map.
  const causes = useMemo(() => new Set(nodes.map((n) => n.top_issue?.cause_ref).filter((r): r is string => Boolean(r))), [nodes]);
  const render = useCallback(
    (id: string) => {
      const n = byId.get(id);
      if (!n) return null;
      return <NodeCard n={n} cause={causes.has(n.id)} root={n.id === refId} selected={selected === n.id} rootAccount={root?.account} accountName={accountName} onSelect={onSelect} />;
    },
    [byId, causes, refId, selected, root, accountName, onSelect],
  );
  const describe = useCallback(
    (id: string): CardInfo | undefined => {
      const n = byId.get(id);
      if (!n) return undefined;
      const dangling = n.dangling || n.kind === "other";
      return {
        title: dangling ? typeOf(n) || n.name : n.name,
        subtitle: dangling ? n.description || "not connected" : typeOf(n),
        dashed: dangling || (n.not_read?.length ?? 0) > 0,
        accent: n.id === refId,
      };
    },
    [byId, refId],
  );
  const toolbarStart = (
    <>
      {hidden > 0 && (
        <span data-hidden title="Each resource shows its nearest neighbours first">
          {hidden === 1 ? "1 more resource not drawn" : `${hidden} more resources not drawn`}
        </span>
      )}
      <span className="inline-flex items-center gap-2">
        <span aria-hidden="true">Hops</span>
        <div role="group" aria-label="Hops" className="inline-flex rounded-control border border-ink-500 bg-surface-raised p-0.5">
          {([1, 2, 3] as const).map((h) => (
            <button
              key={h}
              type="button"
              aria-pressed={hops === h}
              onClick={() => onHops(h)}
              className={clsx("min-h-6 rounded px-2.5 text-xs font-medium", hops === h ? "bg-accent-subtle text-ink-50" : "text-ink-300 hover:text-ink-100")}
            >
              {h}
            </button>
          ))}
        </div>
      </span>
    </>
  );
  return (
    <>
      <Canvas
        layout={plan}
        alternative={across}
        drawerOpen={drawerOpen}
        reveal={drawerOpen ? selected : null}
        readable={READABLE_ZOOM}
        toolbarStart={toolbarStart}
        label={`What is up to ${hops} hops from ${root?.name ?? "the resource"}`}
        renderNode={render}
        describe={describe}
        active={selected ?? refId}
        fileName="aws-topology-focus"
      />
      <Legend keys={keys} />
    </>
  );
}
