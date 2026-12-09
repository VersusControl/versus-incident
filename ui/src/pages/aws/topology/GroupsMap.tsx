import { useCallback, useMemo } from "react";
import { Info } from "lucide-react";
import {
  accountDisplay,
  byTypeText,
  countText,
  groupRuleText,
  nodeCount,
  resourceTypeWords,
  UNGROUPED_ID,
  type TopologyLink,
  type TopologyNode,
} from "@/lib/awsEstate";
import { severityWord, tierSeverity } from "@/lib/severity";
import { Canvas, Legend } from "./Canvas";
import { READABLE_ZOOM } from "./layout";
import type { CardInfo } from "./exportMap";
import { layoutGroups } from "./layout";
import { NodeShell, Tag } from "./MapNode";
import { nodeIcon } from "./nodeIcons";

// The Groups level: inside one account, its groups as cards that name the
// rule that made them, Ungrouped as a card of its own (never hidden), and
// what the groups link to outside the account as cards of their own.
// Opening a group shows its members the same way, with the other groups
// as outside ends.

function resourcesText(n: TopologyNode): string {
  const r = nodeCount(n, "resources");
  if (r.state === "not_read") return "Resources not read";
  return `${countText(r.n, r.state)} ${r.n === 1 && r.state === "read" ? "resource" : "resources"}`;
}

/** The tier in words: Act now first, else Worth a look; open issues when no tier was read. */
function tierText(n: TopologyNode): { text: string; tier: "act_now" | "worth_a_look" | "not_read" | "open" } | null {
  const act = nodeCount(n, "act_now");
  const worth = nodeCount(n, "worth_a_look");
  // With neither tier nor the total read, the card is not assessed: never drawn as clear.
  if (act.state === "not_read" && worth.state === "not_read" && nodeCount(n, "open_issues").state === "not_read") return { text: "issues not read", tier: "not_read" };
  if ((act.n ?? 0) > 0) return { text: `${countText(act.n, act.state)} act now`, tier: "act_now" };
  if ((worth.n ?? 0) > 0) return { text: `${countText(worth.n, worth.state)} worth a look`, tier: "worth_a_look" };
  const i = nodeCount(n, "open_issues");
  if (i.n === null || i.n === 0) return null;
  return { text: `${countText(i.n, i.state)} open ${i.n === 1 && i.state === "read" ? "issue" : "issues"}`, tier: "open" };
}

function TierLine({ n }: { n: TopologyNode }) {
  const t = tierText(n);
  if (!t) return null;
  return (
    <span className={t.tier === "act_now" || t.tier === "worth_a_look" ? severityWord[tierSeverity[t.tier]] : "text-ink-300"} data-tier={t.tier === "open" ? undefined : t.tier}>
      {t.text}
    </span>
  );
}

/** Changes in 24 h, only when the view counts them (the changes lens); left out then means not read. */
function changesText(n: TopologyNode, counted: boolean): string | null {
  const c = nodeCount(n, "changes_24h");
  if (c.state === "not_read") return counted ? "changes not read" : null;
  if (c.n === 0) return null;
  return `${countText(c.n, c.state)} changed in 24 h`;
}

function dotOf(n: TopologyNode): "critical" | "warn" | null {
  if ((nodeCount(n, "act_now").n ?? 0) > 0) return "critical";
  if ((nodeCount(n, "worth_a_look").n ?? 0) > 0 || (nodeCount(n, "open_issues").n ?? 0) > 0) return "warn";
  return null;
}

function GroupCard({
  g,
  selected,
  changesCounted,
  onSelect,
  onOpen,
}: {
  g: TopologyNode;
  selected: boolean;
  changesCounted: boolean;
  onSelect: (n: TopologyNode) => void;
  onOpen: (n: TopologyNode) => void;
}) {
  const changed = changesText(g, changesCounted);
  const tier = tierText(g);
  const line = [resourcesText(g), tier?.text, changed].filter(Boolean).join(" · ");
  return (
    <NodeShell
      icon={nodeIcon(g)}
      title={
        <button
          type="button"
          onClick={() => onSelect(g)}
          aria-pressed={selected}
          className="line-clamp-2 rounded text-left [overflow-wrap:anywhere] hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
          title={g.name}
        >
          {g.name}
        </button>
      }
      titleText={g.name}
      tag={
        <Tag long title={`Made by ${groupRuleText(g)}`} attrs={{ "data-rule": true }}>
          {groupRuleText(g)}
        </Tag>
      }
      subtitle={
        <>
          {resourcesText(g)}
          {tier && (
            <>
              {" · "}
              <TierLine n={g} />
            </>
          )}
          {changed && <span> · {changed}</span>}
        </>
      }
      subtitleText={line}
      dot={dotOf(g)}
      dotLabel={tier?.text}
      selected={selected}
      aside={
        <button type="button" className="text-xs text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent" onClick={() => onOpen(g)}>
          Open ›
        </button>
      }
      attrs={{ "data-group": g.group }}
    />
  );
}

function UngroupedCard({ g, total, selected, onSelect }: { g: TopologyNode; total: number | null; selected: boolean; onSelect: (n: TopologyNode) => void }) {
  const r = nodeCount(g, "resources");
  const share = total && r.n !== null ? Math.round((r.n / total) * 100) : null;
  const types = g.by_type && Object.keys(g.by_type).length > 0 ? `: ${byTypeText(g.by_type)}` : "";
  const tier = tierText(g);
  return (
    <NodeShell
      icon={nodeIcon(g)}
      title="Ungrouped"
      titleText="Ungrouped"
      tag={share !== null && r.state === "read" ? <Tag>{share}%</Tag> : undefined}
      subtitle={
        <>
          {resourcesText(g)}
          {types}
          {tier && (
            <>
              {" · "}
              <TierLine n={g} />
            </>
          )}
        </>
      }
      subtitleText={`${resourcesText(g)}${g.by_type ? `: ${byTypeText(g.by_type, 20)}` : ""}`}
      dot={dotOf(g)}
      dotLabel={tier?.text}
      selected={selected}
      aside={
        <button type="button" className="text-xs text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent" onClick={() => onSelect(g)}>
          Move resources ›
        </button>
      }
      attrs={{ "data-group": g.group }}
    />
  );
}

function issuesText(n: TopologyNode): string | null {
  const i = nodeCount(n, "open_issues");
  if (i.n === null || i.n === 0) return null;
  return `${countText(i.n, i.state)} open ${i.n === 1 && i.state === "read" ? "issue" : "issues"}`;
}

function MemberCard({ n, onFocus }: { n: TopologyNode; onFocus: (id: string) => void }) {
  const dashed = n.dangling || (n.not_read?.length ?? 0) > 0;
  const type = resourceTypeWords(n.type ?? "", n.service);
  const line = dashed ? `${type} · not read: ${n.not_read?.join(", ") ?? ""}` : [type, issuesText(n)].filter(Boolean).join(" · ");
  return (
    <NodeShell
      as="button"
      onClick={() => onFocus(n.id)}
      icon={nodeIcon(n)}
      title={<span className="font-mono">{n.name}</span>}
      titleText={`${type} ${n.name}`}
      subtitle={line}
      subtitleText={line}
      dot={(nodeCount(n, "open_issues").n ?? 0) > 0 ? "warn" : null}
      dotLabel={issuesText(n) ?? undefined}
      variant={dashed ? "not_connected" : "default"}
      attrs={{ "data-node": n.id }}
    />
  );
}

function outsideWords(n: TopologyNode, accountName: (id: string) => string): { title: string; line: string } {
  if (n.kind === "account") return { title: accountDisplay({ id: n.account ?? n.id, name: accountName(n.account ?? n.id) }), line: "account" };
  if (n.kind === "group") return { title: n.name, line: "group" };
  return { title: n.name || n.description || "", line: n.dangling ? n.description || "not connected" : resourceTypeWords(n.type ?? "", n.service) };
}

function OutsideCard({ n, accountName }: { n: TopologyNode; accountName: (id: string) => string }) {
  const w = outsideWords(n, accountName);
  const dashed = n.dangling || (n.kind === "account" && n.label !== "connected") || n.kind === "other";
  return (
    <NodeShell
      icon={nodeIcon(n)}
      title={w.title}
      titleText={n.description || w.title}
      subtitle={w.line}
      subtitleText={w.line}
      variant={dashed ? "not_connected" : "default"}
      aside={<Info size={14} className="text-ink-300" aria-hidden="true" />}
      attrs={{ "data-pill": n.id }}
    />
  );
}

export function GroupsMap({
  nodes,
  links,
  opened,
  selected,
  lenses,
  onSelect,
  onOpen,
  onFocus,
  accountName,
  drawerOpen = false,
}: {
  /** The lenses the answer was drawn with; "changes" means change counts are expected. */
  lenses?: string[];
  nodes: TopologyNode[];
  links: TopologyLink[];
  /** The group opened, when the view shows one group's members. */
  opened: string | null;
  selected: string | null;
  onSelect: (n: TopologyNode) => void;
  onOpen: (n: TopologyNode) => void;
  onFocus: (ref: string) => void;
  accountName: (id: string) => string;
  /** The details drawer is open over the map's right side: the map's controls move clear of it. */
  drawerOpen?: boolean;
}) {
  const isCard = useMemo(() => (opened ? (n: TopologyNode) => n.kind === "resource" && n.group === opened : (n: TopologyNode) => n.kind === "group"), [opened]);
  const plan = useMemo(() => layoutGroups(nodes, links, isCard), [nodes, links, isCard]);
  const across = useMemo(() => layoutGroups(nodes, links, isCard, 3, "TB"), [nodes, links, isCard]);
  const byId = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);
  const cardIds = useMemo(() => new Set(plan.cards.map((n) => n.id)), [plan]);
  const groups = nodes.filter((n) => n.kind === "group");
  // The share needs an exact total: any group not read or capped leaves it unknown.
  const resources = groups.reduce<number | null>((sum, g) => (sum === null || g.resources == null || g.resources_capped ? null : sum + g.resources), 0);
  const changesCounted = (lenses ?? []).includes("changes") || groups.some((g) => g.changes_24h != null);
  const keys = ["configured"];
  if (links.some((l) => l.kind === "may_access")) keys.push("may_access");
  if (links.some((l) => l.kind === "inferred")) keys.push("inferred");
  if (plan.edges.some((l) => l.sides === "one")) keys.push("one");
  if (plan.pills.some((n) => n.dangling || n.kind === "other")) keys.push("not_connected");
  const render = useCallback(
    (id: string) => {
      const n = byId.get(id);
      if (!n) return null;
      if (!cardIds.has(id)) return <OutsideCard n={n} accountName={accountName} />;
      if (n.kind === "resource") return <MemberCard n={n} onFocus={onFocus} />;
      if (n.group === UNGROUPED_ID) return <UngroupedCard g={n} total={resources} selected={selected === n.id} onSelect={onSelect} />;
      return <GroupCard g={n} selected={selected === n.id} changesCounted={changesCounted} onSelect={onSelect} onOpen={onOpen} />;
    },
    [byId, cardIds, accountName, onFocus, resources, selected, onSelect, changesCounted, onOpen],
  );
  const describe = useCallback(
    (id: string): CardInfo | undefined => {
      const n = byId.get(id);
      if (!n) return undefined;
      if (!cardIds.has(id)) {
        const w = outsideWords(n, accountName);
        return { title: w.title, subtitle: w.line, dashed: n.dangling || n.kind === "other" };
      }
      if (n.kind === "resource") return { title: n.name, subtitle: resourceTypeWords(n.type ?? "", n.service), dashed: n.dangling || (n.not_read?.length ?? 0) > 0 };
      return { title: n.group === UNGROUPED_ID ? "Ungrouped" : n.name, subtitle: [resourcesText(n), tierText(n)?.text].filter(Boolean).join(" · "), accent: selected === n.id };
    },
    [byId, cardIds, accountName, selected],
  );
  return (
    <div className="min-w-0">
      <Canvas
        layout={plan}
        alternative={across}
        drawerOpen={drawerOpen}
        reveal={drawerOpen ? selected : null}
        readable={READABLE_ZOOM}
        label={opened ? "The group's resources and their links" : "Groups and the links between them"}
        renderNode={render}
        describe={describe}
        active={selected}
        fileName={opened ? "aws-topology-group" : "aws-topology-groups"}
      />
      <Legend keys={keys} />
    </div>
  );
}
