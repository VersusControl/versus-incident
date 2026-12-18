import { Component, lazy, Suspense, useState, type ReactNode } from "react";
import { Link, useParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import { Check, Copy } from "lucide-react";
import { SkCard } from "@/components/Skeleton";
import { useToast } from "@/components/toastContext";
import { copyText } from "@/lib/clipboard";
import { loadLazyModule } from "@/lib/lazyModule";
import { useRetryUnlessForbidden } from "@/lib/access";
import { api, ApiError, type AwsIssue, type AwsIssueDetail, type AwsIssueEvidence, type AwsIssueStep } from "@/lib/api";
import { AwsOff, AwsPage, NoAccounts, PageError } from "../shared/AwsPage";
import { useAwsConnector } from "../shared/useAwsConnector";
import { useAwsAccounts } from "../shared/useAwsAccounts";
import { RejectDialog } from "./RejectDialog";
import { TargetHealthStrip } from "./TargetHealthStrip";
import { isTargetItem } from "./targetHealth";
import { RegionWords, SeverityPill, StateBadge } from "./parts";
import { useIssuesWrite } from "./useIssuesWrite";
import { actorWords, causeEmptyText, causeFound, dayOf, eventWords, evidenceSourceWords, staleWrite, whenWords, whereParts } from "./issueWords";

// AWS / Issues / one issue: the title and one muted line of where and
// since; the evidence chain (proven, assumed, not read); the likely cause;
// what to do, with commands to copy exactly; the impact as a Topology
// focus; and the activity from the issue's events. Acknowledge and Reject
// show only with the issues write permission; a rejected issue shows who,
// when and why on one line, with Reopen. User text is rendered as text.

const EVIDENCE_LABEL: Record<string, string> = { proven: "Proven", assumed: "Assumed", not_read: "Not read" };

function Card({
  id,
  title,
  link,
  className,
  children,
}: {
  id: string;
  title: string;
  link?: { to: string; label: string };
  className?: string;
  children: React.ReactNode;
}) {
  return (
    <section className={clsx("card min-w-0", className)} aria-labelledby={id} data-section={id}>
      <div className="card-header shrink-0">
        <h2 id={id} className="card-title">
          {title}
        </h2>
        {link && (
          <Link to={link.to} className="text-xs text-link hover:underline">
            {link.label} ›
          </Link>
        )}
      </div>
      {children}
    </section>
  );
}

function EvidenceItem({ e }: { e: AwsIssueEvidence }) {
  const notRead = e.status === "not_read";
  // The source is named in words, never by its key.
  const source = e.source ? evidenceSourceWords(e.source) : undefined;
  const sub = notRead ? e.reason || source : [source, e.status === "assumed" ? e.reason : undefined].filter(Boolean).join(", ");
  return (
    <li
      className={clsx(
        "flex items-start justify-between gap-3 rounded border px-3 py-2",
        notRead ? "border-dashed border-ink-500 text-ink-300" : "border-ink-500/40",
      )}
      data-evidence={e.status}
    >
      <span className="min-w-0">
        <span className={clsx("block break-words text-sm", notRead ? "text-ink-300" : "text-ink-50")}>
          <RegionWords text={e.text} />
        </span>
        {sub && <span className="block break-words text-xs text-ink-300">{sub}</span>}
      </span>
      <span
        className={clsx(
          "shrink-0 rounded-full border px-2 py-0.5 text-2xs",
          e.status === "proven" ? "border-ink-300 text-ink-100" : e.status === "assumed" ? "border-dashed border-ink-400 text-ink-200" : "border-dashed border-ink-500 text-ink-300",
        )}
      >
        {EVIDENCE_LABEL[e.status] ?? e.status}
      </span>
    </li>
  );
}

/** A command as text, with a button that copies exactly that string. */
function CommandBlock({ command }: { command: string }) {
  const toast = useToast();
  const [copied, setCopied] = useState(false);
  return (
    <div className="mt-1.5 flex items-start gap-2 rounded border border-ink-500/60 bg-surface-sunken px-3 py-2" data-command>
      {/* Wraps anywhere rather than cutting off; no hyphen is added, so the shown text is the copied text. */}
      <pre className="min-w-0 flex-1 whitespace-pre-wrap font-mono text-xs text-ink-50 [hyphens:none] [overflow-wrap:anywhere]">{command}</pre>
      <button
        type="button"
        className="btn shrink-0"
        aria-label="Copy command"
        onClick={async () => {
          const ok = await copyText(command);
          if (!ok) {
            toast.push({ tone: "error", title: "Copy failed", description: "Select the command and copy it manually." });
            return;
          }
          setCopied(true);
          window.setTimeout(() => setCopied(false), 1600);
        }}
      >
        {copied ? <Check size={12} aria-hidden="true" /> : <Copy size={12} aria-hidden="true" />}
        {copied ? "Copied" : "Copy"}
      </button>
    </div>
  );
}

function Steps({ steps }: { steps: AwsIssueStep[] }) {
  return (
    <ol className="space-y-3 p-4">
      {steps.map((s, i) => (
        <li key={i} className="flex items-start gap-3" data-step>
          <span className="mt-0.5 flex h-5 w-5 shrink-0 items-center justify-center rounded-full border border-ink-500 text-2xs text-ink-200">{i + 1}</span>
          <span className="min-w-0 flex-1">
            <span className="block break-words text-sm text-ink-50">
              <RegionWords text={s.text} />
            </span>
            {s.command && <CommandBlock command={s.command} />}
            {s.console && (
              <span className="mt-1 block break-words text-xs text-ink-300">
                <span className="text-ink-200">Console:</span> {s.console}
              </span>
            )}
          </span>
        </li>
      ))}
    </ol>
  );
}

function topologyHref(d: AwsIssueDetail): string {
  const p = new URLSearchParams();
  const arn = d.impact.owner.startsWith("arn:");
  p.set("level", arn ? "focus" : "groups");
  p.set("account", d.impact.account);
  if (arn) p.set("ref", d.impact.owner);
  else if (d.impact.group_id) p.set("group", d.impact.group_id);
  return `/aws/topology?${p.toString()}`;
}

// The map and its drawing library load only when an issue shows its map, so
// the queue and the issue load without them. A fresh lazy component per try,
// because React keeps a failed one failed.
function lazyFocusMap() {
  return lazy(async () => {
    const m = await loadLazyModule(() => import("../topology/FocusMap"), "FocusMap");
    return { default: m.FocusMap };
  });
}

/** A map that fails to load or draw fails only the Impact card, with a way to try again. */
class MapBoundary extends Component<{ children: ReactNode; onRetry: () => void }, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  componentDidCatch(error: unknown) {
    console.error("The issue map could not be shown", error);
  }

  render() {
    if (!this.state.failed) return this.props.children;
    return (
      <p className="m-4 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" role="alert" data-map-failed>
        The map could not be loaded.{" "}
        <button
          type="button"
          className="text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
          onClick={() => {
            this.props.onRetry();
            this.setState({ failed: false });
          }}
        >
          Try again
        </button>
      </p>
    );
  }
}

/** Holds the map's place while it loads: the hops row, a map-sized block and the key. */
function MapPlaceholder() {
  return (
    <div className="space-y-2 p-4" role="status" aria-busy="true" aria-label="Loading the map" data-map-loading>
      <div className="ml-auto h-6 w-28 rounded-control bg-ink-600/50" />
      <div className="h-[320px] rounded-card bg-ink-600/30" />
    </div>
  );
}

function Impact({ detail, accountName }: { detail: AwsIssueDetail; accountName: (id: string) => string }) {
  const [hops, setHops] = useState<1 | 2 | 3>(1);
  const [selected, setSelected] = useState<string | null>(null);
  const [FocusMap, setFocusMap] = useState(lazyFocusMap);
  const { account, region, owner } = detail.impact;
  const focusable = owner.startsWith("arn:");
  const focus = useQuery({
    queryKey: ["aws-topology", "issue-focus", account, region ?? "", owner, hops],
    queryFn: () => api.awsTopology({ level: "focus", account, region, ref: owner, hops }),
    enabled: focusable,
    retry: false,
  });
  let body: React.ReactNode;
  if (!focusable) {
    body = <p className="px-4 py-4 text-sm text-ink-200">This issue covers the whole account, so there is no single resource to draw.</p>;
  } else if (focus.isPending) {
    body = <div className="p-4"><SkCard lines={3} /></div>;
  } else if (focus.isError && focus.error instanceof ApiError && focus.error.status === 404) {
    // The topology answers 404 for a resource it does not hold yet: not a read gap.
    body = (
      <p className="m-4 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" data-not-drawn>
        Not in the topology yet: this resource is not on the map
      </p>
    );
  } else if (focus.isError || !focus.data?.enabled) {
    body = (
      <p className="m-4 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" data-not-read>
        Not read: the map around this resource could not be read
      </p>
    );
  } else if (focus.data.too_many || focus.data.nodes.length === 0) {
    body = (
      <p className="m-4 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" data-not-drawn>
        {focus.data.hint?.text || "The resource is not on the map yet"}
      </p>
    );
  } else {
    body = (
      <MapBoundary onRetry={() => setFocusMap(lazyFocusMap)}>
        <Suspense fallback={<MapPlaceholder />}>
          <FocusMap
            nodes={focus.data.nodes}
            links={focus.data.links}
            refId={focus.data.ref || owner}
            selected={selected}
            onSelect={setSelected}
            hops={hops}
            onHops={setHops}
            accountName={accountName}
          />
        </Suspense>
      </MapBoundary>
    );
  }
  return (
    <Card id="impact" title="Impact" link={{ to: topologyHref(detail), label: "Open in Topology" }}>
      {body}
    </Card>
  );
}

/** How many events show before "Show all". */
const ACTIVITY_SHOWN = 8;

/**
 * The issue's events, newest first. On a wide screen the card takes the
 * height the left column leaves and scrolls inside, so a long history never
 * makes the page taller; past ACTIVITY_SHOWN events the rest wait behind
 * "Show all".
 */
function Activity({ detail, className }: { detail: AwsIssueDetail; className?: string }) {
  const [all, setAll] = useState(false);
  const events = [...detail.events].sort((a, b) => (b.seq ?? 0) - (a.seq ?? 0) || b.at.localeCompare(a.at));
  const listed = all ? events : events.slice(0, ACTIVITY_SHOWN);
  const more = events.length - ACTIVITY_SHOWN;
  return (
    <Card id="activity" title="Activity" className={clsx("flex flex-col", className)}>
      {events.length === 0 ? (
        <p className="px-4 py-4 text-sm text-ink-300">No activity yet</p>
      ) : (
        <>
          <div
            className="min-h-0 flex-1 overflow-y-auto focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent"
            tabIndex={0}
            role="region"
            aria-label="Activity events"
            data-activity-scroll
          >
            <ol className="space-y-3 p-4">
              {listed.map((e, i) => {
                const w = eventWords(e);
                return (
                  <li key={`${e.seq ?? i}-${e.at}`} className="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-3 text-sm" data-event={e.kind}>
                    <time dateTime={e.at} className="font-mono text-xs tabular-nums text-ink-300">
                      {whenWords(e.at)}
                    </time>
                    <span className="min-w-0">
                      <span className="block break-words text-ink-100">{w.title}</span>
                      {w.detail && <span className="block whitespace-pre-line break-words text-xs text-ink-300">{w.detail}</span>}
                    </span>
                  </li>
                );
              })}
            </ol>
          </div>
          {more > 0 && (
            <div className="shrink-0 border-t border-ink-500/40 px-4 py-2 text-xs">
              <button type="button" className="text-link hover:underline" aria-expanded={all} onClick={() => setAll((v) => !v)} data-activity-all>
                {all ? "Show fewer" : `Show all ${events.length.toLocaleString("en-US")}`}
              </button>
            </div>
          )}
        </>
      )}
    </Card>
  );
}

function LikelyCause({ issue }: { issue: AwsIssue }) {
  const c = issue.cause;
  const changesHref = `/aws/changes?account=${encodeURIComponent(issue.account)}`;
  return (
    <Card id="likely-cause" title="Likely cause" link={causeFound(c) ? { to: changesHref, label: "Open in Changes" } : undefined}>
      {causeFound(c) ? (
        <div className="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-3 p-4 text-sm" data-cause>
          <time dateTime={c.at} className="font-mono text-xs tabular-nums text-ink-300">
            {whenWords(c.at)}
          </time>
          <span className="min-w-0">
            <span className="block break-words text-ink-50">
              <RegionWords text={c.text} />
              {c.actor ? ` by ${c.actor}` : ""}
            </span>
            {c.change && <span className="block break-words text-xs text-ink-300">{c.change}</span>}
          </span>
        </div>
      ) : (
        <p className="px-4 py-4 text-sm text-ink-300" data-no-cause>
          {causeEmptyText(c)}
        </p>
      )}
    </Card>
  );
}

function notFound(error: unknown): boolean {
  return error instanceof ApiError && error.status === 404 && (error.body as { code?: string } | undefined)?.code === "not_found";
}

export function AwsIssuePage() {
  const { id = "" } = useParams();
  const known = useAwsAccounts();
  const canWrite = useIssuesWrite();
  const retry = useRetryUnlessForbidden();
  const toast = useToast();
  const qc = useQueryClient();
  const [rejecting, setRejecting] = useState(false);
  const connector = useAwsConnector();
  const detail = useQuery({
    queryKey: ["aws-issue", id],
    queryFn: () => api.awsIssue(id),
    enabled: connector === "on",
    retry: (n, e) => !notFound(e) && retry(n, e),
  });

  const reread = () => {
    void qc.invalidateQueries({ queryKey: ["aws-issue", id] });
    void qc.invalidateQueries({ queryKey: ["aws-issues"] });
  };
  const applied = (res: { issue: AwsIssue }) => {
    qc.setQueryData<AwsIssueDetail>(["aws-issue", id], (old) => (old ? { ...old, issue: res.issue } : old));
    void qc.invalidateQueries({ queryKey: ["aws-issue", id] });
    void qc.invalidateQueries({ queryKey: ["aws-issues"] });
    void qc.invalidateQueries({ queryKey: ["aws-overview"] });
  };
  const failed = (what: string) => (e: unknown) => {
    const body = e instanceof ApiError ? (e.body as { error?: string } | undefined) : undefined;
    toast.push({ tone: "error", title: `The issue could not be ${what}`, description: body?.error });
    // Refused because the issue changed: show it as it is now.
    if (staleWrite(e)) reread();
  };
  const acknowledge = useMutation({ mutationFn: () => api.awsIssueAcknowledge(id), onSuccess: applied, onError: failed("acknowledged") });
  const reopen = useMutation({ mutationFn: () => api.awsIssueReopen(id), onSuccess: applied, onError: failed("reopened") });
  const reject = useMutation({
    mutationFn: (b: { reason: string; review_on?: string }) => api.awsIssueReject(id, b),
    onSuccess: (res) => {
      setRejecting(false);
      applied(res);
    },
    // The dialog shows the refusal; the page behind it reads the issue again.
    onError: (e) => {
      if (staleWrite(e)) reread();
    },
  });

  const d = detail.data;
  const issue = d?.issue;
  const crumbs = [{ label: "Issues", to: "/aws/issues" }, ...(issue ? [{ label: issue.title }] : [])];

  const gone = (
    <section className="card p-4 text-sm text-ink-200" data-issue-not-found>
      This issue is no longer kept.{" "}
      <Link to="/aws/issues" className="text-link hover:underline">
        All issues ›
      </Link>
    </section>
  );
  let body: React.ReactNode;
  if (connector === "off") {
    body = <AwsOff />;
  } else if (connector === "no-accounts") {
    body = <NoAccounts />;
  } else if (detail.isPending) {
    body = (
      <div className="space-y-4" data-loading>
        <SkCard lines={2} />
        <SkCard lines={6} />
      </div>
    );
  } else if (detail.isError) {
    body = notFound(detail.error) ? (
      gone
    ) : (
      <PageError error={detail.error} onRetry={() => void detail.refetch()} retrying={detail.isFetching} what="Issues" />
    );
  } else if (!d || d.enabled === false) {
    body = <AwsOff />;
  } else if (!issue) {
    body = gone;
  } else {
    const active = issue.state === "open" || issue.state === "acknowledged" || issue.state === "regressed";
    const busy = acknowledge.isPending || reopen.isPending || reject.isPending;
    const r = issue.rejection;
    // Each target's own read is drawn in the target-health strip, not listed as evidence.
    const evidence = (issue.evidence ?? []).filter((e) => !isTargetItem(e));
    body = (
      <>
        <header className="space-y-1.5" data-issue-head>
          {/* On a phone the title keeps the whole row; the state and actions wrap below it. */}
          <div className="flex flex-wrap items-center gap-3">
            <div className="flex min-w-0 basis-full items-center gap-3 sm:flex-1 sm:basis-0" data-title-row>
              <SeverityPill severity={issue.severity} />
              <h2 className="min-w-0 flex-1 break-words text-lg font-semibold text-ink-50">
                <RegionWords text={issue.title} />
              </h2>
            </div>
            <StateBadge state={issue.state} />
            {canWrite && (
              <span className="flex flex-wrap items-center gap-2" data-actions>
                {(issue.state === "open" || issue.state === "regressed") && (
                  <button type="button" className="btn" onClick={() => acknowledge.mutate()} disabled={busy} data-acknowledge>
                    Acknowledge
                  </button>
                )}
                {active && (
                  <button type="button" className="btn" onClick={() => setRejecting(true)} disabled={busy} data-reject>
                    Reject…
                  </button>
                )}
                {issue.state === "rejected" && (
                  <button type="button" className="btn" onClick={() => reopen.mutate()} disabled={busy} data-reopen>
                    Reopen
                  </button>
                )}
              </span>
            )}
          </div>
          <p className="flex flex-wrap gap-x-3 text-xs text-ink-300" data-where>
            {whereParts(issue, known.name, { firstRead: true }).map((part, i) => (
              <span key={i}>
                <RegionWords text={part} />
              </span>
            ))}
          </p>
          {issue.state === "rejected" && r && (
            <p className="rounded border border-ink-500/60 px-3 py-2 text-xs text-ink-200" data-rejection>
              <span className="font-medium text-ink-100">
                Rejected by {actorWords(r.by)} on {dayOf(r.at)}:
              </span>{" "}
              <span className="whitespace-pre-line break-words">{r.reason}</span>
              {r.review_on && (
                <>
                  {" "}
                  <span className="ml-3 text-ink-300" data-review-on>
                    Review on {r.review_on}
                  </span>
                </>
              )}
            </p>
          )}
          {issue.confirm === "cant_confirm" && (
            <p className="rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" data-cant-confirm>
              Can’t confirm: its data was not read in the latest read, so it stays as last seen.
            </p>
          )}
        </header>
        {/* One row on a wide screen: both columns end at the same height, the last card of each fills the rest. */}
        <div className="grid min-w-0 gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(0,1fr)]" data-issue-columns>
          <div className="flex min-w-0 flex-col gap-4" data-column="left">
            <TargetHealthStrip evidence={issue.evidence} />
            <Card id="evidence" title="Evidence">
              {evidence.length > 0 ? (
                <ul className="space-y-2 p-4">
                  {evidence.map((e, i) => (
                    <EvidenceItem key={i} e={e} />
                  ))}
                </ul>
              ) : (
                <p className="px-4 py-4 text-sm text-ink-300">No evidence recorded</p>
              )}
            </Card>
            <LikelyCause issue={issue} />
            <Card id="what-to-do" title="What to do" className="lg:flex-1">
              {(issue.steps ?? []).length > 0 ? <Steps steps={issue.steps ?? []} /> : <p className="px-4 py-4 text-sm text-ink-300">No steps for this issue</p>}
            </Card>
          </div>
          <div className="flex min-w-0 flex-col gap-4" data-column="right">
            <Impact detail={d} accountName={known.name} />
            {/* No height of its own on a wide screen: it fills what the left column sets, and scrolls inside. */}
            <Activity detail={d} className="lg:min-h-[16rem] lg:flex-1 lg:basis-0 lg:overflow-hidden" />
          </div>
        </div>
      </>
    );
  }

  return (
    <AwsPage title="Issues" crumbs={crumbs}>
      {body}
      {rejecting && (
        <RejectDialog
          count={1}
          onCancel={() => {
            setRejecting(false);
            reject.reset();
          }}
          onReject={(b) => reject.mutate(b)}
          pending={reject.isPending}
          error={reject.error}
        />
      )}
    </AwsPage>
  );
}
