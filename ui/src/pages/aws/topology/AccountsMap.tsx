import { useCallback, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Tag as TagIcon } from "lucide-react";
import { useToast } from "@/components/toastContext";
import { api, ApiError } from "@/lib/api";
import { accountCount, accountDisplay, countText, countWords, notReadBadge, ROLE_LABEL, type TopologyLink, type TopologyNode } from "@/lib/awsEstate";
import { Canvas, Legend } from "./Canvas";
import { ACCOUNTS_READABLE_ZOOM, ACCOUNTS_WHOLE_ZOOM } from "./layout";
import type { CardInfo } from "./exportMap";
import { layoutAccounts } from "./layout";
import { NodeShell, Tag } from "./MapNode";
import { nodeIcon } from "./nodeIcons";

// The Accounts level: the organization's accounts in a soft frame, the hub
// first and its spokes after it, and every other account we have evidence
// of in the Other accounts column on the right. Links are bundled per pair
// of accounts; an account's links out of the organization are one line to
// the column, counted by the accounts it reaches.

/** The resources line in words, for hover titles and the downloaded picture. */
function resourcesWords(a: TopologyNode): string {
  if (a.read === "not_read") return notReadBadge(a.not_read_reason);
  const r = accountCount(a, "resources");
  const issues = accountCount(a, "open_issues");
  const parts = [r.state === "not_read" ? "resources not read" : `${countText(r.n, r.state)} resources`];
  if (a.read === "partial" && a.not_read_reason) parts.push(notReadBadge(a.not_read_reason));
  if (issues.state === "not_read") parts.push("issues not read");
  else if ((issues.n ?? 0) > 0) parts.push(`${countText(issues.n, issues.state)} open ${issues.n === 1 && issues.state === "read" ? "issue" : "issues"}`);
  return parts.join(", ");
}

function resourcesLine(a: TopologyNode) {
  if (a.read === "not_read") {
    return (
      <span className="text-ink-300" data-not-read>
        {notReadBadge(a.not_read_reason)}
      </span>
    );
  }
  const r = accountCount(a, "resources");
  const issues = accountCount(a, "open_issues");
  const actNow = accountCount(a, "act_now");
  // A lower bound reads "900+ resources".
  const n = r.state === "not_read" ? "resources not read" : `${countText(r.n, r.state)} resources`;
  // Red only when an Act-now issue is open; other open issues stay neutral.
  const urgent = (actNow.n ?? 0) > 0;
  return (
    <>
      {n}
      {a.read === "partial" && a.not_read_reason && <span> · {notReadBadge(a.not_read_reason)}</span>}
      {issues.state === "not_read" && <span data-tier="not_read">, issues not read</span>}
      {issues.n !== null && issues.n > 0 && (
        <>
          {", "}
          {/* The red is the darker critical text token: AA on the light card. */}
          <span className={urgent ? "text-sev-critical-text" : undefined} data-tier={urgent ? "act_now" : "worth_a_look"}>
            {countText(issues.n, issues.state)} open {issues.n === 1 && issues.state === "read" ? "issue" : "issues"}
          </span>
        </>
      )}
    </>
  );
}

function ConnectedCard({ a, onOpen }: { a: TopologyNode; onOpen: (account: string) => void }) {
  const id = a.account ?? a.id;
  const notRead = a.read === "not_read";
  const detail = a.role_detail || a.description;
  const issues = accountCount(a, "open_issues");
  const act = accountCount(a, "act_now");
  const words = resourcesWords(a);
  // The dot names what the card shows: "3+" is spoken "at least 3".
  const issueWords = countWords(issues.n, issues.state);
  return (
    <NodeShell
      as="button"
      onClick={() => onOpen(id)}
      icon={nodeIcon(a)}
      title={accountDisplay({ id, name: a.name })}
      titleText={`${a.name} (${id})${detail ? `, ${detail}` : ""}`}
      tag={a.role ? <Tag>{ROLE_LABEL[a.role]}</Tag> : undefined}
      subtitle={
        <span data-resources-line>
          {detail && <span>{detail} · </span>}
          {resourcesLine(a)}
        </span>
      }
      subtitleText={[detail, words].filter(Boolean).join(" · ")}
      dot={(act.n ?? 0) > 0 ? "critical" : (issues.n ?? 0) > 0 ? "warn" : null}
      dotLabel={`${issueWords.label ?? countText(issues.n, issues.state)} open issues`}
      variant={notRead ? "not_connected" : a.role === "hub" ? "hub" : "default"}
      attrs={{ "data-account-card": id, "data-state": a.read ?? "read" }}
    />
  );
}

function SameOrgCard({ a }: { a: TopologyNode }) {
  const name = a.name && a.name !== a.account ? a.name : "Management";
  return (
    <NodeShell
      icon={nodeIcon(a)}
      title={name}
      titleText={`${name} (${a.account ?? ""}), same organization, not connected`}
      subtitle={`${accountDisplay({ id: a.account ?? "" })} · Same organization, not connected`}
      subtitleText={`${accountDisplay({ id: a.account ?? "" })}, same organization, not connected`}
      variant="not_connected"
      aside={
        <Link to="/aws/settings" className="text-xs text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent">
          Connect ›
        </Link>
      }
      attrs={{ "data-account-card": a.account, "data-label": "same_org" }}
    />
  );
}

function LabelForm({ id, onDone }: { id: string; onDone: () => void }) {
  const [name, setName] = useState("");
  const qc = useQueryClient();
  const toast = useToast();
  const save = useMutation({
    mutationFn: () => api.saveAwsAccountLabel(id, { label: "known", name: name.trim() }),
    onSuccess: () => {
      toast.push({ tone: "ok", title: "Account labelled" });
      void qc.invalidateQueries({ queryKey: ["aws-topology"] });
      onDone();
    },
    onError: (e) => toast.push({ tone: "error", title: e instanceof ApiError ? e.message : "Couldn't save the label" }),
  });
  return (
    <form
      className="nodrag nopan nowheel absolute left-0 right-0 top-full z-10 mt-1.5 flex items-center gap-1.5 rounded-card border border-ink-500/60 bg-surface-raised p-2 shadow-overlay"
      onSubmit={(e) => {
        e.preventDefault();
        if (name.trim()) save.mutate();
      }}
      onKeyDown={(e) => e.key === "Escape" && onDone()}
    >
      <input
        className="input h-7 min-w-0 flex-1 text-xs"
        aria-label={`Name for account ${id}`}
        placeholder="Name, e.g. our log archive"
        maxLength={128}
        value={name}
        onChange={(e) => setName(e.target.value)}
        autoFocus
      />
      <button type="submit" className="btn btn-primary-strong px-2 py-1" disabled={!name.trim() || save.isPending}>
        Save
      </button>
      <button type="button" className="btn px-2 py-1" onClick={onDone}>
        Cancel
      </button>
    </form>
  );
}

function OtherCard({ a, canWrite }: { a: TopologyNode; canWrite: boolean }) {
  const [labelling, setLabelling] = useState(false);
  const unknown = a.label === "unknown";
  const id = a.account ?? a.id;
  const shown = accountDisplay({ id, name: a.name });
  const line = a.description || (unknown ? "Not labelled" : "Labelled by you");
  return (
    <NodeShell
      icon={nodeIcon(a)}
      title={shown}
      titleText={shown === id ? id : `${shown} (${id})`}
      // The badge goes on the second line, so the name keeps the whole width: a 12-digit ID is never cut.
      subtitle={
        <>
          <Tag>{unknown ? "Unknown" : "Known"}</Tag> {line}
        </>
      }
      subtitleText={`${unknown ? "Unknown" : "Known"}, ${line}`}
      variant="outside"
      aside={
        unknown ? (
          <button
            type="button"
            className="btn-icon nodrag nopan"
            aria-label="Label this account"
            title={canWrite ? "Label this account" : "Your role can't label accounts"}
            disabled={!canWrite}
            aria-expanded={labelling}
            onClick={() => setLabelling((v) => !v)}
          >
            <TagIcon size={14} aria-hidden="true" />
          </button>
        ) : undefined
      }
      attrs={{ "data-account-card": id, "data-label": a.label }}
    >
      {labelling && <LabelForm id={id} onDone={() => setLabelling(false)} />}
    </NodeShell>
  );
}

function FarCard({ n }: { n: TopologyNode }) {
  const far = n.description || n.name;
  const title = n.type === "organization" ? "Organization" : "Not connected";
  return <NodeShell icon={nodeIcon(n)} title={title} titleText={`${title}: ${far}`} subtitle={far} subtitleText={far} variant="not_connected" attrs={{ "data-far": n.id }} />;
}

export function AccountsMap({
  nodes,
  links,
  canWrite,
  onOpen,
}: {
  nodes: TopologyNode[];
  links: TopologyLink[];
  canWrite: boolean;
  onOpen: (account: string) => void;
}) {
  const plan = useMemo(() => layoutAccounts(nodes, links), [nodes, links]);
  // Other accounts under the organization instead of beside it: drawn when that opens clearly larger.
  const below = useMemo(() => layoutAccounts(nodes, links, "below"), [nodes, links]);
  const byId = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);
  const keys = ["both", "one", "not_connected"];
  if (links.some((l) => l.kind === "may_access")) keys.splice(1, 0, "may_access");
  const render = useCallback(
    (id: string) => {
      const n = byId.get(id);
      if (!n) return null;
      if (n.kind === "account" && n.label === "connected") return <ConnectedCard a={n} onOpen={onOpen} />;
      if (n.kind === "account" && n.label === "same_org") return <SameOrgCard a={n} />;
      if (n.kind === "account") return <OtherCard a={n} canWrite={canWrite} />;
      return <FarCard n={n} />;
    },
    [byId, onOpen, canWrite],
  );
  const describe = useCallback(
    (id: string): CardInfo | undefined => {
      const n = byId.get(id);
      if (!n) return undefined;
      const title = n.kind === "account" ? accountDisplay({ id: n.account ?? n.id, name: n.name }) : n.type === "organization" ? "Organization" : "Not connected";
      const connected = n.kind === "account" && n.label === "connected";
      return {
        title,
        subtitle: connected ? resourcesWords(n) : n.kind === "account" ? (n.label === "same_org" ? "Same organization, not connected" : n.description || (n.label === "unknown" ? "Not labelled" : "Labelled by you")) : n.description || n.name,
        dashed: !connected || n.read === "not_read",
      };
    },
    [byId],
  );
  return (
    <div className="min-w-0">
      <Canvas layout={plan} alternative={below} wholeZoom={ACCOUNTS_WHOLE_ZOOM} readable={ACCOUNTS_READABLE_ZOOM} label="Accounts and the links between them" renderNode={render} describe={describe} fileName="aws-topology-accounts" />
      <Legend keys={keys} />
    </div>
  );
}
