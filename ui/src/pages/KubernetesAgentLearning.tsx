import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { useInfiniteQuery, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { Activity, ArrowDown, BookOpen, Box, CircleCheck, Columns2, GitBranch, Info, ListChecks, TrendingUp, Zap } from "lucide-react";
import { Link } from "react-router-dom";
import { CoverageMarker } from "@/components/CoverageMarker";
import { IconChip } from "@/components/IconChip";
import { PeekPanel } from "@/components/PeekPanel";
import { ApiError, kubernetesLearningFindingsLimit, type KubernetesLearningCluster, type KubernetesLearningFinding, type KubernetesLearningFindingState, type KubernetesLearningFindingValue, type KubernetesLearningLane, type KubernetesLearningLayerState, type KubernetesLearningSetting, type KubernetesLearningStatus, type KubernetesLearningWarning } from "@/lib/api";
import { againstWhat, alertLayerStep, amountLabel, amountText, anomalySettingsExample, deliveryLabel, comparedText, findingNumber, findingsCountText, findingWorkloadLabel, findingValueText, inCores, isFuture, kubernetesAnomalyGuideUrl, kubernetesFindingAlertsUrl, kubernetesLearningStatusPollMs, laneName, laneOrder, laneReason, laneState, learnedText, layerName, layerStateLabel, layerStateTone, learningHeadline, learningLayers, learningWarnings, measuredValues, notReadyPods, noAlertReason, ownLabel, podNoun, ratioText, rolloutPods, scaleMax, seenText, shownUnit, subjectKindLabel, timeMs, titleUnit, utcClock, utcDay, valueName, type LearningHeadline, type RolloutPods } from "@/lib/kubernetesLearning";
import { serverText } from "@/lib/plainText";
import { useAnchoredPopover } from "@/lib/useAnchoredPopover";
import { useKubernetesCluster } from "@/lib/useKubernetesCluster";

const unknown = "Unknown";

/** A small info icon; hovering or focusing it shows the explanation. */
export function InfoTip({ label, children }: { label: string; children: ReactNode }) {
  const { open, triggerProps, panelProps } = useAnchoredPopover({ width: 280 });
  return <>
    <button {...triggerProps} type="button" aria-label={label}
      className="inline-flex size-5 shrink-0 items-center justify-center rounded-control text-ink-400 hover:text-ink-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-link">
      <Info size={12} aria-hidden="true" />
    </button>
    {open && createPortal(<div {...panelProps} role="tooltip" className="fixed overflow-auto rounded-control border border-ink-600 bg-surface-raised p-2 text-xs text-ink-200 shadow-overlay">{children}</div>, document.body)}
  </>;
}

/**
 * Every warning behind the one marker next to the Agent title, each under
 * its lane, and a warning of no lane (or a lane the UI does not know) under
 * the general heading. No warning, no marker.
 */
export function LearningWarnings({ warnings, general = [] }: { warnings?: KubernetesLearningWarning[] | null; general?: string[] }) {
  const all = [...learningWarnings(warnings), ...general.filter(Boolean).map((text) => ({ lane: "", text }))];
  const items = all.map((warning, index) => <div key={index}>
    <p className="font-medium text-ink-100">{warning.lane ? laneName(warning.lane) : "General"}</p>
    <p>{warning.text}</p>
  </div>);
  const label = <>Warnings{" "}<span className="tabular-nums">{all.length}</span></>;
  return <CoverageMarker reasons={items} label={label} heading={null} regionLabel="Learning warning details" listLabel="Learning warnings" />;
}

/** The guide icon: opens how to run the learning worker and where to change its settings. */
function LearningGuideButton({ open, panelId, onToggle }: { open: boolean; panelId: string; onToggle: () => void }) {
  return <button type="button" aria-label="Anomaly detection guide" title="Anomaly detection guide" aria-expanded={open} aria-controls={open ? panelId : undefined} onClick={onToggle}
    className="inline-flex min-h-7 min-w-7 items-center justify-center rounded-control text-ink-300 hover:bg-ink-700 hover:text-ink-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-link"><BookOpen size={14} aria-hidden="true" /></button>;
}

const startLearning = "Turn on the learning worker in your Helm values.";

function LearningGuidePanel({ id, status }: { id: string; status?: KubernetesLearningStatus }) {
  const { cluster, multiple } = useKubernetesCluster();
  const settingsShown = status !== undefined && status.state !== "needs_enterprise" && status.state !== "needs_postgres";
  const guide = <a href={kubernetesAnomalyGuideUrl} target="_blank" rel="noreferrer" className="inline-block text-link underline">Guide</a>;
  // A build that cannot learn gets the guide only: no worker to run yet.
  if (!settingsShown) return <div id={id} role="region" aria-label="Anomaly detection guide" className="min-w-0 basis-full rounded-control border border-ink-600 p-3">{guide}</div>;
  const worker = <div>
    <h5 className="font-medium text-ink-200">Learning worker</h5>
    <p className="mt-1 text-ink-300">{startLearning}</p>
    <div className="mt-1">{guide}</div>
  </div>;
  const live = status.state === "running" || status.state === "not_learning";
  return <div id={id} role="region" aria-label="Anomaly detection guide" className="min-w-0 basis-full space-y-4 rounded-control border border-ink-600 p-3">
    {!live && worker}
    <SettingsExample example={anomalySettingsExample(multiple ? cluster : undefined)} />
    {live && worker}
  </div>;
}

function SettingsExample({ example }: { example: string }) {
  const [copied, setCopied] = useState(false);
  const copy = () => { void navigator.clipboard?.writeText(example).then(() => setCopied(true), () => setCopied(false)); };
  return <div>
    <div className="flex flex-wrap items-center gap-2">
      <h5 className="font-medium text-ink-200">Change in connectors.yaml</h5>
      <button type="button" className="btn" onClick={copy}>{copied ? "Copied" : "Copy"}</button>
    </div>
    <pre aria-label="connectors.yaml example" className="mt-2 overflow-x-auto rounded-control border border-ink-700 p-2 font-mono text-ink-100"><code>{example}</code></pre>
  </div>;
}

/** One lane row's settings side, filled by the Agent tab. */
export interface LaneRowInput {
  lane: string;
  /** The lane's setting; undefined for a lane with no switch. */
  on?: boolean;
  control?: ReactNode;
  /** Next to the lane name: the Edit scope link or the Unsaved tag. */
  nameExtra?: ReactNode;
  /** Replaces the status reason, such as "Stops learning when you save". */
  why?: ReactNode;
  /** What was found for the lane; shown while the worker does not report on it, or the lane is off. */
  found?: ReactNode;
  /** A second line under the reason. */
  below?: ReactNode;
  unsaved?: boolean;
  /** Content under the row, across the table, such as the scope editor. */
  after?: ReactNode;
}

const stateTones: Record<string, string> = {
  Paused: "pill-warn", Learning: "pill-accent", Detecting: "pill-good", Starting: "pill-accent", "Waiting for workloads": "pill-accent", "Waiting for first read": "pill-accent", "Out of date": "pill-warn", Unavailable: "pill-bad",
};

/** A bar that is dashed when its value is unknown, never drawn as empty or zero. */
function Meter({ share, tone = "bg-accent-bright", label }: { share: number | null; tone?: string; label: string }) {
  if (share === null) return <span role="img" aria-label={label} className="block h-1.5 w-full rounded-full border border-dashed border-ink-400" />;
  return <span role="img" aria-label={label} className="block h-1.5 w-full overflow-hidden rounded-full bg-ink-700">
    <span className={`block h-full rounded-full ${tone}`} style={{ width: `${Math.max(0, Math.min(1, share)) * 100}%` }} />
  </span>;
}

function laneStateCell(current: boolean, lanesKnown: boolean, lane: KubernetesLearningLane | undefined, on: boolean | undefined): { state?: string; share?: number | null; text?: string } {
  if (!current) return {};
  if (!lanesKnown) return { state: unknown, share: null, text: unknown };
  if (!lane) return on === false ? { state: "Off", share: 0, text: "Not learning" } : { state: unknown, share: null, text: unknown };
  const learned = typeof lane.learned === "number" && typeof lane.target === "number" ? lane : undefined;
  return {
    state: laneState(lane),
    share: learned ? (learned.target! > 0 ? learned.learned! / learned.target! : 0) : null,
    text: learned ? learnedText(learned.lane, learned.learned!, learned.target!) : unknown,
  };
}

/** The Agent learning card: state, workers, first grace while it lasts, findings today and one row per lane. */
export function LearningCard({ status, anyLaneOn, rows }: { status: UseQueryResult<KubernetesLearningStatus>; anyLaneOn: boolean; rows: LaneRowInput[] }) {
  const { cluster } = useKubernetesCluster();
  const [guideOpen, setGuideOpen] = useState(false);
  const guideId = useId();
  const data = status.data;
  const headline = data ? learningHeadline(data, anyLaneOn, cluster) : undefined;
  const entry = headline?.entry;
  const current = entry !== undefined;
  const lanesKnown = Array.isArray(entry?.lanes);
  const statusLanes = entry?.lanes ?? [];
  const names = [...new Set([...rows.map((row) => row.lane), ...statusLanes.map((lane) => lane.lane)])];
  const order = (lane: string) => { const index = (laneOrder as readonly string[]).indexOf(lane); return index < 0 ? laneOrder.length : index; };
  names.sort((a, b) => order(a) - order(b) || a.localeCompare(b));
  return <section aria-label="Agent learning" className="card min-w-0">
    <header className="card-header flex-wrap gap-3">
      <div className="flex min-w-0 items-center gap-3">
        <IconChip icon={<Activity size={16} />} />
        <h3 className="card-title">Agent learning</h3>
        <LearningGuideButton open={guideOpen} panelId={guideId} onToggle={() => setGuideOpen((value) => !value)} />
      </div>
      {headline && <HeadlinePill headline={headline} />}
      {guideOpen && <LearningGuidePanel id={guideId} status={data} />}
    </header>
    <div role="group" aria-label="Learning status" className="min-w-0">
      {status.isError && <div role="alert" className="px-4 py-3 text-sev-warning-text">Could not load the learning status.<button type="button" className="btn ml-2" onClick={() => void status.refetch()}>Retry</button></div>}
      {!status.isError && !data && <p role="status" className="px-4 py-3 text-ink-300">Loading learning status...</p>}
      {headline && <HeadlineDetail headline={headline} />}
      {data && headline && headline.kind !== "needs_enterprise" && headline.kind !== "needs_postgres" && <LearningStats workers={data.workers} entry={entry} now={timeMs(data.observed_at) ?? Date.now()} />}
      <div role="region" aria-label="What Versus learns from" tabIndex={0} className="overflow-x-auto focus-visible:outline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-link">
        <table className="ddt min-w-[64rem]" aria-label="What Versus learns from">
          {/* The box never scrolls down, and a sticky head would cover its focus ring. */}
          <thead className="!static"><tr><th className="w-14">On</th><th className="w-44">Learns from</th><th className="w-44">State</th><th className="w-[19rem]">Learned</th><th>Why</th></tr></thead>
          <tbody>{names.map((name) => {
            const row = rows.find((item) => item.lane === name);
            const lane = statusLanes.find((item) => item.lane === name);
            const cell = laneStateCell(current, lanesKnown, lane, row?.on);
            const workerReason = row?.on !== false && lane ? laneReason(lane) : undefined;
            // A lane the worker reports on explains itself; with nothing to explain the cell stays empty.
            const reason = row?.why ?? workerReason ?? (lane && row?.on !== false ? undefined : row?.found);
            return <LaneRow key={name} name={name} row={row} cell={cell} reason={reason} />;
          })}</tbody>
        </table>
      </div>
    </div>
  </section>;
}

function LaneRow({ name, row, cell, reason }: { name: string; row?: LaneRowInput; cell: ReturnType<typeof laneStateCell>; reason: ReactNode }) {
  const rowClass = row?.unsaved ? "sev-rail-warn bg-sev-warn/5" : "";
  return <>
    <tr data-lane={name} className={rowClass}>
      <td>{row?.control}</td>
      <td><span className="flex flex-wrap items-center gap-2"><span className="font-medium text-ink-100">{laneName(name)}</span>{row?.nameExtra}</span></td>
      <td>{cell.state && <span className={`pill ${ownLabel(stateTones, cell.state) ?? ""}`}>{cell.state}</span>}</td>
      <td>{cell.text !== undefined && <span className="flex items-center gap-3"><span className="w-32 shrink-0"><Meter share={cell.share ?? null} tone={cell.state === "Paused" ? "bg-sev-warn-solid" : "bg-accent-bright"} label={`${laneName(name)} learned ${cell.text}`} /></span><span className="whitespace-nowrap tabular-nums text-ink-300">{cell.text}</span></span>}</td>
      <td className="min-w-0 [overflow-wrap:anywhere]"><div className={row?.unsaved ? "text-sev-warning-text" : "text-ink-200"}>{reason}</div>{row?.below && <div className="mt-0.5 text-2xs text-ink-300">{row.below}</div>}</td>
    </tr>
    {row?.after && <tr><td colSpan={5}>{row.after}</td></tr>}
  </>;
}

function HeadlinePill({ headline }: { headline: LearningHeadline }) {
  const tone = headline.kind === "running" ? "pill-good" : headline.kind === "starting" ? "pill-accent" : headline.kind === "off" ? "" : "pill-warn";
  return <span role="status" className={`pill ${tone}`}>{headline.kind === "running" && <span aria-hidden="true" className="size-1.5 rounded-full bg-sev-ok" />}{headline.title}</span>;
}

function HeadlineDetail({ headline }: { headline: LearningHeadline }) {
  const lines: ReactNode[] = [];
  if (headline.kind === "not_running") lines.push(<>{headline.detail ?? startLearning} <a href={kubernetesAnomalyGuideUrl} target="_blank" rel="noreferrer" className="text-link underline">How to turn on learning</a></>);
  else if (headline.detail) lines.push(headline.detail);
  if (!lines.length) return null;
  return <div className="border-b border-ink-500/40 px-4 py-3 text-ink-300">{lines.map((line, index) => <p key={index}>{line}</p>)}</div>;
}

function Stat({ label, info, children }: { label: string; info?: ReactNode; children: ReactNode }) {
  return <div className="min-w-0 px-4 py-3">
    <dt className="flex items-center gap-1 text-2xs uppercase tracking-wider text-ink-300">{label}{info}</dt>
    <dd className="mt-1 flex min-w-0 flex-wrap items-baseline gap-x-3 gap-y-1">{children}</dd>
  </div>;
}

function LearningStats({ workers, entry, now }: { workers: number | null; entry?: KubernetesLearningCluster; now: number }) {
  // The grace cell is drawn only while the grace is in effect.
  const grace = isFuture(entry?.first_grace_ends_at, now) ? entry?.first_grace_ends_at : undefined;
  const today = entry?.findings_today;
  const columns = !entry ? "" : grace ? "sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,2fr)]" : "sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]";
  return <dl aria-label="Learning summary" className={`grid grid-cols-1 divide-ink-500/40 border-b border-ink-500/40 sm:divide-x ${columns}`}>
    <Stat label="Learning workers"><span className="text-2xl font-semibold tabular-nums text-ink-50">{typeof workers === "number" ? workers : unknown}</span></Stat>
    {entry && <>
      {grace && <Stat label="Ready to alert" info={<InfoTip label="About Ready to alert">From this time, Versus knows enough to alert on findings. It sends alerts only for the kinds of findings you turn on.</InfoTip>}>
        <span className="text-2xl font-semibold tabular-nums text-ink-50">{utcDay(grace)}</span><span className="tabular-nums text-ink-300">{utcClock(grace)} UTC</span>
      </Stat>}
      <Stat label="Findings today">
        {today ? <>
          <span className="text-2xl font-semibold tabular-nums text-ink-50">{today.total}</span>
          <span role="img" aria-label={`${today.shadow} not alerted, ${today.notified} alerted`} className="flex h-1.5 w-44 overflow-hidden rounded-full bg-ink-700">
            <span className="h-full bg-ink-400" style={{ width: `${today.total ? today.shadow / today.total * 100 : 0}%` }} />
            <span className="h-full bg-sev-ok" style={{ width: `${today.total ? today.notified / today.total * 100 : 0}%` }} />
          </span>
          <span className="flex gap-3 text-ink-300"><span className="inline-flex items-center gap-1"><i aria-hidden="true" className="size-2 rounded-sm bg-ink-400" />{today.shadow} not alerted</span><span className="inline-flex items-center gap-1"><i aria-hidden="true" className="size-2 rounded-sm bg-sev-ok" />{today.notified} alerted</span></span>
        </> : <><span className="text-2xl font-semibold text-ink-50">{unknown}</span><span className="w-44"><Meter share={null} label="Findings today unknown" /></span></>}
      </Stat>
    </>}
  </dl>;
}

function errorCode(error: unknown): string | undefined {
  const body = error instanceof ApiError ? error.body as { code?: unknown } | undefined : undefined;
  return typeof body?.code === "string" ? body.code : undefined;
}

// The server stops a filtered read at its row limit and can return an empty
// page with a cursor; one read follows that many empty pages before showing
// what it has.
const findingsEmptyPageReads = 5;

type FindingsTab = KubernetesLearningFindingState | "lookup";

const findingKey = (finding: KubernetesLearningFinding) => `${finding.cluster}/${finding.key}`;

/**
 * The Findings card: open and ended findings, newest first in the server's
 * order, paged by cursor, and the workload lookup as the third tab. A build
 * or worker that has no findings gets one line and no tabs.
 */
export function LearningFindings({ status }: { status: UseQueryResult<KubernetesLearningStatus> }) {
  const state = status.data?.state;
  const blocked = state === "needs_enterprise" ? "Needs Enterprise" : state === "needs_postgres" ? "Needs a Postgres database" : state === "not_running" ? "Learning is not running" : undefined;
  const header = (tabs?: ReactNode) => <header className="card-header flex-wrap gap-3">
    <div className="flex min-w-0 flex-wrap items-center gap-3"><IconChip icon={<ListChecks size={16} />} /><h3 className="card-title">Findings</h3>{tabs}</div>
  </header>;
  if (!status.data && !status.isError) return <section aria-label="Findings" className="card min-w-0">{header()}<p role="status" className="px-4 py-3 text-ink-300">Loading...</p></section>;
  if (blocked) return <section aria-label="Findings" className="card min-w-0">{header()}<p className="px-4 py-3 text-ink-300">{blocked}</p></section>;
  return <FindingsTabs header={header} now={timeMs(status.data?.observed_at) ?? Date.now()} alerts={alertContext(status.data)} />;
}

/** What the status knows about when and for what a cluster alerts; known only when it is about one cluster. */
interface AlertContext { cluster: string; graceEndsAt?: string | null; layers?: KubernetesLearningSetting }

function alertContext(status?: KubernetesLearningStatus): AlertContext | undefined {
  if (status?.clusters?.length !== 1) return undefined;
  const [entry] = status.clusters;
  return { cluster: entry.cluster, graceEndsAt: entry.first_grace_ends_at, layers: status.effective_settings?.alert_layers };
}

function FindingsTabs({ header, now, alerts }: { header: (tabs?: ReactNode) => ReactNode; now: number; alerts?: AlertContext }) {
  const [tab, setTab] = useState<FindingsTab>("open");
  const [selected, setSelected] = useState<{ key: string; last: KubernetesLearningFinding }>();
  // Both lists are read so each tab shows its count, selected or not.
  const open = useFindings("open"), ended = useFindings("ended");
  const findings = tab === "ended" ? ended : open;
  const items = tab === "lookup" ? undefined : findings.items;
  const current = selected ? items?.find((item) => findingKey(item) === selected.key) : undefined;
  // The panel keeps the finding by key across list reads; its last data
  // stays when it is no longer listed.
  if (selected && current && current !== selected.last) setSelected({ key: selected.key, last: current });
  const counts = { open: findingsCountText(open.items, open.query.hasNextPage), ended: findingsCountText(ended.items, ended.query.hasNextPage) };
  const choose = (next: FindingsTab) => { setTab(next); setSelected(undefined); };
  const tabs = <div role="tablist" aria-label="Finding state" className="flex gap-1">
    {(["open", "ended", "lookup"] as const).map((value) => <button key={value} type="button" role="tab" aria-selected={tab === value} onClick={() => choose(value)}
      className={`inline-flex min-h-7 items-center gap-1.5 rounded-control px-2.5 text-xs ${tab === value ? "bg-accent-subtle text-ink-50 ring-1 ring-accent/40" : "text-ink-300 hover:bg-ink-700 hover:text-ink-100"}`}>
      {value === "open" ? "Open" : value === "ended" ? "Ended" : "Look up"}
      {value !== "lookup" && counts[value] !== undefined && <span className="tabular-nums text-ink-300">{counts[value]}</span>}
    </button>)}
  </div>;
  return <section aria-label="Findings" className="card min-w-0">
    {header(tabs)}
    {tab === "lookup" ? <WorkloadLookup /> : <FindingsList tab={tab} findings={findings} selectedKey={selected?.key} onSelect={(finding) => setSelected({ key: findingKey(finding), last: finding })} onEnded={() => choose("ended")} now={now} alerts={alerts} />}
    {selected && <FindingPanel finding={current ?? selected.last} listed={current !== undefined} now={now} alerts={alerts} onClose={() => setSelected(undefined)} />}
  </section>;
}

function useFindings(state: KubernetesLearningFindingState) {
  const { client, key } = useKubernetesCluster();
  const queryKey = key("kubernetes-learning-findings", state);
  const query = useInfiniteQuery({
    queryKey,
    queryFn: async ({ pageParam, signal }) => {
      let cursor = pageParam;
      for (let read = 1; ; read++) {
        const page = await client.kubernetesLearningFindings({ state, cursor, limit: kubernetesLearningFindingsLimit }, signal);
        if (!Array.isArray(page.items) || page.items.length || !page.next_cursor || page.next_cursor === cursor || read >= findingsEmptyPageReads) return page;
        cursor = page.next_cursor;
      }
    },
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor || undefined,
    retry: false,
    refetchInterval: kubernetesLearningStatusPollMs,
  });
  const pages = query.data?.pages;
  const known = pages?.every((page) => Array.isArray(page.items));
  const items = known ? pages!.flatMap((page) => page.items ?? []) : undefined;
  return { query, queryKey, pages, items };
}

function FindingsList({ tab, findings, selectedKey, onSelect, onEnded, now, alerts }: { tab: KubernetesLearningFindingState; findings: ReturnType<typeof useFindings>; selectedKey?: string; onSelect: (finding: KubernetesLearningFinding) => void; onEnded: () => void; now: number; alerts?: AlertContext }) {
  const queryClient = useQueryClient();
  const { query, queryKey, pages, items } = findings;
  const cursorLost = query.isFetchNextPageError && errorCode(query.error) === "invalid_cursor";
  return <div className="min-w-0">
    {query.isPending && <p role="status" className="px-4 py-3 text-ink-300">Loading findings...</p>}
    {query.isError && !pages && <p role="alert" className="px-4 py-3 text-sev-warning-text">Could not load the findings.<button type="button" className="btn ml-2" onClick={() => void query.refetch()}>Retry</button></p>}
    {pages && !items && <p className="px-4 py-3 text-ink-300">The findings could not be read. Check the Versus server log.</p>}
    {items && !items.length && (query.hasNextPage ? <p className="px-4 py-3 text-ink-300">Nothing in the newest findings. Load more to see older ones.</p>
      : <div className="flex flex-col items-center gap-2 px-4 py-8 text-center">
        <CircleCheck size={24} aria-hidden="true" className="text-sev-ok-text" />
        <p className="text-sm text-ink-100">{tab === "open" ? "No open findings" : "No ended findings"}</p>
        {tab === "open" && <button type="button" className="text-link hover:underline" onClick={onEnded}>See ended findings</button>}
      </div>)}
    {items && items.length > 0 && <div className="overflow-x-auto">
      <table className="ddt min-w-[66rem] table-fixed" aria-label={`${tab === "open" ? "Open" : "Ended"} findings`}>
        <colgroup><col className="w-24" /><col className="w-64" /><col /><col className="w-60" /><col className="w-28" /><col className="w-32" /><col className="w-20" /></colgroup>
        <thead><tr><th>Resource</th><th>Workload</th><th>What happened</th><th>Values</th><th><span className="inline-flex items-center gap-1">Status<InfoTip label="About the status">Alerted: Versus sent an alert. Not alerted: the finding is only listed here. Select the label to see why.</InfoTip></span></th><th aria-sort="descending"><span className="inline-flex items-center gap-1 whitespace-nowrap">First seen<ArrowDown size={12} aria-hidden="true" data-sort-arrow /></span></th><th className="text-right">Seen</th></tr></thead>
        <tbody>{items.map((finding) => <FindingRow key={findingKey(finding)} finding={finding} active={findingKey(finding) === selectedKey} onSelect={() => onSelect(finding)} now={now} alerts={alerts} />)}</tbody>
      </table>
    </div>}
    {cursorLost && <p role="alert" className="px-4 py-3 text-sev-warning-text">This list changed since you opened it.<button type="button" className="btn ml-2" onClick={() => void queryClient.resetQueries({ queryKey, exact: true })}>Reload</button></p>}
    {query.isFetchNextPageError && !cursorLost && <p role="alert" className="px-4 py-3 text-sev-warning-text">Could not load more findings. Try again.</p>}
    {items && query.hasNextPage && !cursorLost && <div className="px-4 py-3"><button type="button" className="btn" disabled={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()}>{query.isFetchingNextPage ? "Loading..." : "Load more"}</button></div>}
  </div>;
}

/** Time to move the pointer from the label to its help before it closes. */
const helpCloseMs = 200;

/** Alerted, or Not alerted with the reason and what to do about it. */
function DeliveryPill({ finding, now, alerts }: { finding: KubernetesLearningFinding; now: number; alerts?: AlertContext }) {
  if (finding.delivery === "notified") return <span className="pill pill-good">{deliveryLabel(finding.delivery)}</span>;
  const label = deliveryLabel(finding.delivery) || unknown;
  if (!finding.shadow_reason) return <span className="pill whitespace-nowrap">{label}</span>;
  return <HelpPill label={label}><NoAlertHelp finding={finding} reason={finding.shadow_reason} now={now} alerts={alerts?.cluster === finding.cluster ? alerts : undefined} /></HelpPill>;
}

/** A label that shows its help on hover, focus or tap, and never passes the click to the row it is in. */
function HelpPill({ label, children }: { label: string; children: ReactNode }) {
  const { open, setOpen, triggerProps, panelProps } = useAnchoredPopover({ width: 400 });
  const closing = useRef<number>();
  const keep = () => window.clearTimeout(closing.current);
  useEffect(() => () => window.clearTimeout(closing.current), []);
  const show = () => { keep(); setOpen(true); };
  const leave = () => {
    keep();
    closing.current = window.setTimeout(() => { if (document.activeElement !== triggerProps.ref.current) setOpen(false); }, helpCloseMs);
  };
  return <span className="inline-flex" onClick={(event) => event.stopPropagation()}>
    <span className="pill whitespace-nowrap" onClick={() => { triggerProps.ref.current?.focus(); show(); }} onMouseEnter={show} onMouseLeave={leave}>{label}
      <button {...triggerProps} type="button" aria-label="Why no alert was sent" aria-describedby={open ? panelProps.id : undefined}
        className="-mr-1 inline-flex size-5 shrink-0 items-center justify-center rounded-control text-ink-400 hover:text-ink-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-link">
        <Info size={12} aria-hidden="true" />
      </button>
    </span>
    {open && createPortal(<div {...panelProps} role="tooltip" onMouseEnter={keep}
      className="fixed space-y-2 overflow-auto whitespace-normal rounded-control border border-ink-600 bg-surface-raised p-3 text-left text-xs text-ink-200 shadow-overlay">{children}</div>, document.body)}
  </span>;
}

/** Why a finding sent no alert, then what to do when the reader can act on it. */
function NoAlertHelp({ finding, reason, now, alerts }: { finding: KubernetesLearningFinding; reason: string; now: number; alerts?: AlertContext }) {
  const text = noAlertReason(reason, finding.layer);
  if (reason === "agent_mode") return <p>{text} To turn them on, choose Detect in Admin &gt; Agent mode.</p>;
  if (reason === "first_grace") {
    // The grace time shows only while the grace runs; a past or unknown one leaves the reason alone.
    const ends = alerts?.graceEndsAt;
    return <><p>{text}</p>{ends && isFuture(ends, now) && utcDay(ends) && <p className="text-ink-300">{`Ready to alert ${utcDay(ends)} ${utcClock(ends)} UTC.`}</p>}</>;
  }
  const step = reason === "layer_in_shadow" ? alertLayerStep(finding.layer, finding.cluster, alerts?.layers) : undefined;
  if (!step) return <p>{text}</p>;
  if (step.on) return <p>Alerts were off for findings from {layerName(finding.layer)} when this one was found. They are on now.</p>;
  const code = (value: string) => <code className="break-words font-mono text-ink-50">{value}</code>;
  return <>
    <p>{text} To turn them on, add {code(step.value)} to {step.ownList && "this cluster's "}{code("alert_layers")} in {code("connectors.yaml")}.</p>
    <pre className="whitespace-pre-wrap rounded-control border border-ink-700 bg-surface p-2 font-mono text-2xs text-ink-100"><code>{step.example}</code></pre>
    {!step.complete && <p>Keep the values already in the list.</p>}
    <p>The learning worker reads the saved file within about 30 seconds, without a restart.</p>
    <p>With Helm, set it under {code("anomalyDetection")} in your values file, then run {code("helm upgrade")}.</p>
  </>;
}

/** How often a finding was seen: "1 time", "20 times". */
function seenTimes(repeats: number | null | undefined): string {
  return typeof repeats === "number" ? `${repeats} ${repeats === 1 ? "time" : "times"}` : unknown;
}

function FindingRow({ finding, active, onSelect, now, alerts }: { finding: KubernetesLearningFinding; active: boolean; onSelect: () => void; now: number; alerts?: AlertContext }) {
  return <tr data-active={active || undefined} data-finding={finding.key} className="cursor-pointer" onClick={onSelect}>
    <td className="text-ink-300">{subjectKindLabel(finding.subject_kind)}</td>
    <td className="min-w-0"><button type="button" className="block max-w-full truncate whitespace-nowrap text-left font-medium text-ink-50 hover:underline focus-visible:outline focus-visible:outline-2 focus-visible:outline-link" title={finding.subject} onClick={(event) => { event.stopPropagation(); onSelect(); }}>{findingWorkloadLabel(finding)}</button></td>
    <td data-verdict className="whitespace-normal break-words text-ink-200">{serverText(finding.verdict, unknown)}</td>
    <td><FindingValuesCell values={finding.values} /></td>
    <td><DeliveryPill finding={finding} now={now} alerts={alerts} /></td>
    <td className="whitespace-nowrap tabular-nums text-ink-200">{seenText(finding.first_seen, now)}</td>
    <td className="whitespace-nowrap text-right tabular-nums text-ink-200">{seenTimes(finding.repeats)}</td>
  </tr>;
}

const capitalLabel = (text: string) => text.slice(0, 1).toUpperCase() + text.slice(1);

/** Each value by name with its unit, the ratio and what it is compared with; a rollout as "0 of 1 new Pod ready". Null values are unknown. */
function FindingValuesCell({ values }: { values: KubernetesLearningFindingValue[] | null | undefined }) {
  if (!Array.isArray(values)) return <span className="text-ink-300">{unknown}</span>;
  const pods = rolloutPods(values);
  const measured = measuredValues(values);
  return <div role="group" aria-label="Values" className="space-y-0.5 tabular-nums">
    {pods && (pods.ready !== null && pods.wanted !== null
      ? <p className="flex flex-wrap gap-x-3"><span className="font-medium text-ink-50">{pods.ready} of {pods.wanted}</span><span className="text-ink-300">new {podNoun(pods.wanted)} ready</span></p>
      : <p className="flex flex-wrap gap-x-3"><span><span className="font-medium text-ink-50">{pods.ready ?? unknown}</span> <span className="text-ink-300">ready</span></span><span className="text-ink-300">Waiting for a node {pods.notScheduled ?? unknown}</span><span className="text-ink-300">Wanted {pods.wanted ?? unknown}</span></p>)}
    {measured.map((value, index) => <p key={`${value.name}-${index}`} title={findingValueText(value)} className="flex flex-wrap gap-x-3">
      <span>{amountLabel(value) && <span className="text-ink-300">{amountLabel(value)} </span>}<span className="font-medium text-ink-50">{amountText(value.value, shownUnit(value))}</span></span>
      {ratioText(value.ratio) && <span className="text-sev-warning-text">{ratioText(value.ratio)}</span>}
      {comparedText(value) ? <span className="basis-full text-ink-300">{comparedText(value)}</span> : value.against_what && <span className="text-ink-300">{againstWhat(value)}</span>}
    </p>)}
  </div>;
}

function PanelSection({ title, trailing, children }: { title: ReactNode; trailing?: ReactNode; children: ReactNode }) {
  return <section className="rounded-card border border-ink-600 bg-surface p-4">
    <div className="mb-3 flex flex-wrap items-center justify-between gap-2"><h4 className="flex items-center gap-2 text-2xs uppercase tracking-wider text-ink-300">{title}</h4>{trailing}</div>
    {children}
  </section>;
}

/** The finding behind a clicked row, drawn only from what the finding stores. */
function FindingPanel({ finding, listed, now, alerts, onClose }: { finding: KubernetesLearningFinding; listed: boolean; now: number; alerts?: AlertContext; onClose: () => void }) {
  const pods = rolloutPods(finding.values);
  const measured = measuredValues(finding.values);
  return <PeekPanel open onClose={onClose} size="wide" ariaLabel="Finding details"
    title={<span className="flex min-w-0 items-center gap-2"><span className="pill shrink-0">{subjectKindLabel(finding.subject_kind)}</span><span className="min-w-0 break-words" title={finding.subject} data-finding-title>{findingWorkloadLabel(finding)}</span></span>}>
    <div className="space-y-4 text-xs">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <p className="min-w-0 flex-1 text-base font-semibold text-ink-50">{serverText(finding.verdict, unknown)}</p>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {!listed && <span className="pill">No longer listed</span>}
          {finding.state === "ended" && <span className="pill">Ended{finding.end_reason && <InfoTip label="Why it ended">{serverText(finding.end_reason, "This is no longer happening.")}</InfoTip>}</span>}
          <PanelDelivery finding={finding} alerts={alerts} now={now} />
        </div>
      </div>
      {finding.churn && <span className="pill">During {finding.churn}</span>}
      {pods && <RolloutView pods={pods} />}
      {measured.map((value, index) => <ValueView key={`${value.name}-${index}`} value={value} />)}
      <TimelineView finding={finding} now={now} />
      <LearnedState finding={finding} />
    </div>
  </PeekPanel>;
}

function PanelDelivery({ finding, alerts, now }: { finding: KubernetesLearningFinding; alerts?: AlertContext; now: number }) {
  const pill = <DeliveryPill finding={finding} now={now} alerts={alerts} />;
  if (finding.delivery === "notified") return <span className="flex items-center gap-2">{pill}{finding.incident_id && <Link className="text-link hover:underline" to={`/incidents/${encodeURIComponent(finding.incident_id)}`}>Incident</Link>}</span>;
  return <span className="flex flex-wrap items-center gap-2">{pill}{finding.shadow_reason === "layer_in_shadow" && <a href={kubernetesFindingAlertsUrl} target="_blank" rel="noreferrer" className="text-link underline">How to turn on alerts</a>}</span>;
}

const podTileLimit = 12;

/** "0 of 1 ready" and one tile per new Pod that is not ready, named by cause. */
function RolloutView({ pods }: { pods: RolloutPods }) {
  const notReady = notReadyPods(pods);
  const unschedulable = Math.min(notReady, pods.notScheduled ?? 0);
  const tiles = Array.from({ length: Math.min(notReady, podTileLimit) }, (_, index) => index < unschedulable ? "Waiting for a node" : "Not ready");
  return <PanelSection title={`New ${podNoun(2)}`}>
    <div className="flex flex-wrap items-start gap-6">
      <div>
        <p className="flex items-baseline gap-2"><span className="text-3xl font-semibold tabular-nums text-ink-50">{pods.ready ?? unknown}</span><span className="text-sm text-ink-200">{pods.wanted !== null ? `of ${pods.wanted} ready` : "ready"}</span></p>
        <p className="mt-2 flex flex-wrap gap-4 text-ink-300">
          <span className="inline-flex items-center gap-1.5"><i aria-hidden="true" className="size-2 rounded-full bg-sev-ok" />Ready {pods.ready ?? unknown}</span>
          <span className="inline-flex items-center gap-1.5"><i aria-hidden="true" className="size-2 rounded-full bg-sev-warn" />Waiting for a node {pods.notScheduled ?? unknown}</span>
          {pods.wanted === null && <span>Wanted {unknown}</span>}
        </p>
      </div>
      {tiles.length > 0 && <ul aria-label={`New ${podNoun(notReady)} not ready`} className="flex flex-wrap gap-2">
        {tiles.map((cause, index) => <li key={index} className="flex items-center gap-2 rounded-control border border-dashed border-sev-warn/60 bg-sev-warn/5 px-3 py-2">
          <Box size={16} aria-hidden="true" className="text-sev-warning-text" />
          <span><span className="block text-ink-100">New Pod</span><span className="block text-2xs text-sev-warning-text">{cause}</span></span>
        </li>)}
        {notReady > tiles.length && <li className="self-center text-ink-300">+{notReady - tiles.length}</li>}
      </ul>}
    </div>
  </PanelSection>;
}

/** The value against the usual value as two bars on one scale, then the ratio from 1×. */
function ValueView({ value: measured }: { value: KubernetesLearningFindingValue }) {
  const value = inCores(measured);
  const title = <>{valueName(value.name)}<span className="normal-case">{titleUnit(value)}</span></>;
  if (typeof value.against !== "number") return <PanelSection title={title}><p className="flex flex-wrap gap-x-3"><span className="text-lg font-semibold tabular-nums text-ink-50">{amountText(value.value, shownUnit(value))}</span>{value.against_what && <span className="text-ink-300">{againstWhat(value)}</span>}</p></PanelSection>;
  const max = scaleMax(Math.max(value.value, value.against));
  const at = (number: number) => `${Math.max(0, Math.min(1, number / max)) * 100}%`;
  const ticks = [0, max / 2, max];
  const ratio = typeof value.ratio === "number" && Number.isFinite(value.ratio) ? value.ratio : null;
  const ratioMax = Math.max(5, Math.ceil(ratio ?? 0));
  const ratioAt = (number: number) => `${Math.max(0, Math.min(1, number / ratioMax)) * 100}%`;
  return <>
    <PanelSection title={title}>
      <div className="grid grid-cols-[minmax(7rem,max-content)_minmax(0,1fr)] items-center gap-x-4 gap-y-3">
        <span className="tabular-nums text-sev-warning-text">{amountText(value.value, shownUnit(value))}</span>
        <span className="relative block h-2.5 rounded-full bg-ink-700"><span role="img" aria-label={`Value ${amountText(value.value, shownUnit(value))}`} className="absolute inset-y-0 left-0 rounded-full bg-sev-warn-solid" style={{ width: at(value.value) }} /><span aria-hidden="true" className="absolute -inset-y-2 border-l border-dashed border-ink-100" style={{ left: at(value.against) }} /></span>
        <span className="max-w-40 tabular-nums text-ink-300"><span className="block text-2xs">{capitalLabel(againstWhat(value))}</span><span className="block">{amountText(value.against, shownUnit(value))}</span></span>
        <span className="relative block h-2.5 rounded-full bg-ink-700"><span role="img" aria-label={`${capitalLabel(againstWhat(value))} ${amountText(value.against, shownUnit(value))}`} className="absolute inset-y-0 left-0 rounded-full bg-ink-400" style={{ width: at(value.against) }} /><span aria-hidden="true" className="absolute -inset-y-2 border-l border-dashed border-ink-100" style={{ left: at(value.against) }} /></span>
        <span />
        <span aria-hidden="true" className="flex justify-between text-2xs tabular-nums text-ink-300">{ticks.map((tick) => <span key={tick}>{findingNumber(tick)}</span>)}</span>
      </div>
    </PanelSection>
    <PanelSection title={`Compared with ${againstWhat(value)}`}>
      <div className="grid grid-cols-[minmax(7rem,max-content)_minmax(0,1fr)] items-center gap-x-4">
        <span className="text-2xl font-semibold tabular-nums text-sev-warning-text">{ratioText(ratio) ?? unknown}</span>
        {ratio === null ? <Meter share={null} label="Ratio unknown" /> : <span className="block">
          <span aria-hidden="true" className="relative mb-1 block h-4 text-2xs text-ink-300"><span className="absolute -translate-x-1/2 whitespace-nowrap" style={{ left: ratioAt(1) }}>1</span><span className="absolute right-0">{ratioMax} times</span></span>
          <span role="img" aria-label={`${ratioText(ratio)}, compared with ${againstWhat(value)}`} className="relative block h-2.5 rounded-full bg-ink-700">
            <span className="absolute inset-y-0 left-0 rounded-l-full bg-ink-400" style={{ width: ratioAt(Math.min(1, ratio)) }} />
            {ratio > 1 && <span className="absolute inset-y-0 rounded-r-full bg-sev-warn-solid" style={{ left: ratioAt(1), width: `calc(${ratioAt(ratio)} - ${ratioAt(1)})` }} />}
            <span className="absolute -inset-y-1 border-l-2 border-ink-50" style={{ left: ratioAt(1) }} />
          </span>
        </span>}
      </div>
    </PanelSection>
  </>;
}

/** One bar from first seen to last seen, a Now marker and the count; no per-occurrence marks. */
function TimelineView({ finding, now }: { finding: KubernetesLearningFinding; now: number }) {
  const first = timeMs(finding.first_seen), last = timeMs(finding.last_seen);
  const times = typeof finding.repeats === "number" ? `Seen ${seenTimes(finding.repeats)}` : "Count unknown";
  if (first === undefined || last === undefined) return <PanelSection title="Timeline" trailing={<span className="font-medium text-ink-100">{times}</span>}><Meter share={null} label="Timeline unknown" /><p className="mt-2 text-ink-300">First seen {seenText(finding.first_seen, now)}</p></PanelSection>;
  // The scale runs a little past both ends, so the Now marker and its label
  // sit inside the bar's width instead of on its right edge.
  const latest = Math.max(now, last);
  const pad = Math.max((latest - first) * 0.1, 60_000);
  const start = first - pad, end = latest + pad;
  const at = (time: number) => `${(time - start) / (end - start) * 100}%`;
  return <PanelSection title="Timeline" trailing={<span className="font-medium text-ink-100">{times}</span>}>
    {/* The label row is 16 px tall; the bar starts 24 px down and the dashed line rises 4 px above it, leaving a 4 px gap under the label. */}
    <div className="relative pt-6">
      <span aria-hidden="true" data-now-label className="absolute top-0 -translate-x-1/2 whitespace-nowrap text-2xs leading-4 text-ink-300" style={{ left: at(now) }}>Now</span>
      <span role="img" aria-label={`First seen ${seenText(finding.first_seen, now)} last seen ${seenText(finding.last_seen, now)}`} className="relative block h-2 rounded-full bg-ink-700">
        <span className="absolute inset-y-0 min-w-1 rounded-full bg-sev-warn-solid" style={{ left: at(first), width: `calc(${at(last)} - ${at(first)})` }} />
        <span data-now-line className="absolute -inset-y-1 border-l border-dashed border-ink-100" style={{ left: at(now) }} />
      </span>
      <p className="mt-2 flex justify-between gap-3 tabular-nums text-ink-300"><span>First seen {seenText(finding.first_seen, now)}</span><span>Last seen {seenText(finding.last_seen, now)}</span></p>
    </div>
  </PanelSection>;
}

/** The finding's workload field, "namespace/name", as the lookup's two parts; undefined when it is empty or not in that shape. */
function workloadTarget(workload: string | null | undefined): { namespace: string; workload: string } | undefined {
  if (typeof workload !== "string") return undefined;
  const slash = workload.indexOf("/");
  if (slash <= 0 || slash === workload.length - 1 || workload.indexOf("/", slash + 1) >= 0) return undefined;
  return { namespace: workload.slice(0, slash), workload: workload.slice(slash + 1) };
}

function useWorkloadState(target?: { namespace: string; workload: string }) {
  const { client, key } = useKubernetesCluster();
  return useQuery({
    queryKey: key("kubernetes-learning-workload", target?.namespace, target?.workload),
    queryFn: ({ signal }) => client.kubernetesLearningWorkload(target!.namespace, target!.workload, signal),
    enabled: target !== undefined,
    retry: false,
  });
}

function LearnedState({ finding }: { finding: KubernetesLearningFinding }) {
  const target = workloadTarget(finding.workload);
  const result = useWorkloadState(target);
  const data = result.data;
  return <PanelSection title="What Versus learned">
    {!target ? <LayerTiles raised={finding.layer} />
      : result.isPending ? <p className="text-ink-300">Loading...</p>
        : result.isError ? <p className="text-sev-warning-text">Could not load what Versus learned.</p>
          : data?.state === "needs_enterprise" ? <p className="text-ink-300">Needs Enterprise</p>
            : <>{data?.state === "unknown" && <p className="mb-3 text-ink-300">{noLearnedState}</p>}<LayerTiles states={data?.layer_states} raised={finding.layer} /></>}
  </PanelSection>;
}

const noLearnedState = "Versus has no learning data for this workload.";

const layerIcons = { baseline: Activity, sibling: Columns2, version: GitBranch, trend: TrendingUp } as const;

/**
 * One tile per layer with its state; the layer that raised the finding is
 * outlined. The server reports no state for Trend, so its tile shows when it
 * raised the finding, or once a state is sent, and never as "Unknown".
 */
function LayerTiles({ states, raised }: { states?: KubernetesLearningLayerState[] | null; raised?: string }) {
  const list = Array.isArray(states) ? states : [];
  const shown = learningLayers.filter((layer) => layer !== "trend" || raised === layer || list.some((item) => item?.layer === layer));
  return <ul aria-label="Compared with" className={`grid gap-3 ${shown.length > 3 ? "sm:grid-cols-2" : "sm:grid-cols-3"}`}>{shown.map((layer) => {
    const entry = list.find((item) => item?.layer === layer);
    const Icon = layerIcons[layer];
    const isRaised = raised === layer;
    return <li key={layer} data-layer={layer} data-raised={isRaised || undefined} className={`relative rounded-control border p-3 ${isRaised ? "border-accent-bright bg-accent-subtle/30" : "border-ink-600 bg-surface-raised"}`}>
      <p className="flex items-center gap-2 font-medium text-ink-100"><Icon size={14} aria-hidden="true" className="text-ink-300" />{layerName(layer)}</p>
      {isRaised && <Zap size={12} aria-label="Raised this finding" className="absolute right-2 top-2 text-link" />}
      {(entry || layer !== "trend") && <p className="mt-2 flex items-center gap-1"><span className={`pill ${layerStateTone(entry?.state)}`}>{layerStateLabel(entry?.state)}</span>{entry?.reason && <InfoTip label={`About ${layerName(layer)}`}>{serverText(entry.reason, "Check the Versus server log for the cause.")}</InfoTip>}</p>}
    </li>;
  })}</ul>;
}

/** The Look up tab: one workload's learned state, by namespace and name. */
function WorkloadLookup() {
  const [namespace, setNamespace] = useState("");
  const [workload, setWorkload] = useState("");
  const [target, setTarget] = useState<{ namespace: string; workload: string }>();
  const result = useWorkloadState(target);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const ns = namespace.trim(), name = workload.trim();
    if (ns && name) setTarget({ namespace: ns, workload: name });
  };
  const data = result.data;
  const open = data?.open_findings;
  return <section aria-label="Workload lookup" className="space-y-4 p-4">
    <form className="flex flex-wrap items-end gap-3" onSubmit={submit}>
      <label className="flex flex-col gap-1 text-2xs uppercase tracking-wider text-ink-300">Namespace<input className="input w-48 normal-case tracking-normal" value={namespace} onChange={(event) => setNamespace(event.target.value)} /></label>
      <label className="flex max-w-full flex-col gap-1 text-2xs uppercase tracking-wider text-ink-300">Workload<input className="input w-72 max-w-full normal-case tracking-normal" value={workload} onChange={(event) => setWorkload(event.target.value)} /></label>
      <button type="submit" className="btn" disabled={!namespace.trim() || !workload.trim()}>Look up</button>
    </form>
    {target && <div role="status" aria-label="Workload state" className="rounded-card border border-ink-600 p-4">
      {result.isPending && <p className="text-ink-300">Loading...</p>}
      {result.isError && <p className="text-sev-warning-text">Could not load this workload.</p>}
      {data && (data.state === "needs_enterprise" ? <p className="text-ink-300">Needs Enterprise</p> : data.state === "unknown" ? <p className="text-ink-300">{noLearnedState} Check the namespace and the name.</p> : <div className="space-y-3">
        <p className="flex flex-wrap items-center gap-3">
          <span className="font-medium text-ink-50">{target.namespace}/{target.workload}</span>
          {typeof open !== "number" ? <span className="text-ink-300">Open findings unknown</span>
            : open === 0 ? <span className="text-ink-300">No open findings</span>
              : <span className="text-ink-100">{open} open {open === 1 ? "finding" : "findings"}</span>}
        </p>
        <LayerTiles states={data.layer_states} />
      </div>)}
    </div>}
  </section>;
}
