import { useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { useNavigate } from "react-router-dom";
import { Activity, ArrowRight, ChevronDown, ChevronRight, Clock, History, TriangleAlert, X } from "lucide-react";
import { CoverageMarker } from "@/components/CoverageMarker";
import { ApiError, type KubernetesChange, type KubernetesChangesPage, type KubernetesCrashEvent, type KubernetesIssue, type KubernetesResource } from "@/lib/api";
import { changePageCount, counted, crashDetail, criticalPillText, primaryRowButton, evidencePills, overviewCount, pillToneText, terminationKey, warningPillText, warningSummary, changeText, restartsText, ruleDetail, ruleText } from "@/lib/kubernetesEvidence";
import { kubernetesCheckingAccess, useBrokenIssues, useKubernetesCluster, useKubernetesCrashes, useKubernetesQuery } from "@/lib/useKubernetesCluster";
import { KubernetesWarnings } from "./KubernetesWarnings";
import { breakHistoryUnavailable, changesNotLoaded, issueWarnings, timelineWarnings } from "./kubernetesWarningItems";
import "./KubernetesResourceTimeline.css";
import { BreakLogRateStrip, LogWindowBracket } from "./KubernetesBreakLogs";
import { useBreakLogs } from "@/lib/useKubernetesBreakLogs";
import { logWindowCaptionSize, logWindowText } from "@/lib/kubernetesLogWindowText";
import { evidenceLoading, settledSync } from "@/lib/kubernetesPending";
import { KubernetesPendingNote } from "@/components/KubernetesPendingNote";
import { KubernetesHistorySaveNotice } from "@/components/KubernetesHistorySaveNotice";
import { KubernetesHistoryOffNotice } from "@/components/KubernetesAccessNotices";
import { countsKnown, useKubernetesNamespaceAccess } from "@/lib/kubernetesNamespaceAccess";
import { ResourceLogsButton } from "@/components/ResourceLogsButton";
import { useQueryClient } from "@tanstack/react-query";
import { datedClock, dateTimeLabel, fullClock } from "@/lib/kubernetesClock";
import { refreshFailureLabel } from "@/lib/kubernetesLiveFailure";

function clock(value?: string) {
  return datedClock(value && Number.isFinite(Date.parse(value)) ? value : undefined, fullClock) ?? "Time unavailable";
}

const savedHistoryUnavailable = "Saved break history could not be read. Versus tries again on the next refresh.";

/**
 * When the row's issue broke (or was first seen). A row without a usable time
 * says the time is unknown and why. Only a page that reports its saved break
 * history unavailable names that reason: a row can be partial for other causes
 * (truncated history, kinds this identity cannot read), which say nothing
 * about saved history.
 */
/**
 * "2 of 3 pods affected". A total below the count (a rollout's surge Pod
 * counted against the desired replicas) is left out, so the line never reads
 * as more affected than there are. An issue that is not a break counts what
 * its rule counts: warning events, the stuck workload, nodes or pods.
 */
function affectedText(issue: Pick<KubernetesIssue, "count" | "of" | "broken" | "root" | "rule">): string {
  const of = issue.of && issue.of >= issue.count ? issue.of : undefined;
  if (!issue.broken && issue.rule === "event.warning") return counted(issue.count, "event");
  const noun = issue.root.kind === "Node" ? "node" : !issue.broken && issue.rule === "workload.rollout_stalled" ? "workload" : "pod";
  return `${issue.count}${of ? ` of ${of}` : ""} ${noun}${(of ?? issue.count) === 1 ? "" : "s"} affected`;
}

function IssueRowTime({ issue, historyUnavailable }: { issue: KubernetesIssue; historyUnavailable: boolean }) {
  const value = issue.broken ? issue.broke_at : issue.first_seen;
  const known = Boolean(value && Number.isFinite(Date.parse(value)));
  const savedHistoryMissing = historyUnavailable && Boolean(issue.partial);
  const reason = savedHistoryMissing ? savedHistoryUnavailable : issue.broken ? "The cluster did not report when this broke." : "The cluster did not report when this was first seen.";
  return <>
    <span className="inline-flex items-center gap-1 whitespace-nowrap font-mono text-ink-300" title={known ? undefined : reason}><Clock size={12} aria-hidden="true" />{known ? <>{issue.broken ? "Broke" : "First seen"} <time dateTime={value}>{clock(value)}</time></> : issue.broken ? "Break time unknown" : "First seen time unknown"}</span>
    {!known && savedHistoryMissing && <span data-row-reason className="text-2xs text-ink-300" title={savedHistoryUnavailable}>Saved history unavailable</span>}
  </>;
}

function range(from?: string, to?: string) {
  return from && to ? `${clock(from)} – ${clock(to)}` : "Time range unknown";
}

function changeDescription(change: KubernetesChange) {
  if (change.kind === "ConfigMap" || change.kind === "Secret") return "changed, content not shown";
  return change.fields?.map((field) => `${field.from || "∅"} → ${field.to || "∅"}`).join(", ") || changeText(change.type);
}

export function BreakTimelineLane({ issue, changes, crashes, since, until, onSelectChange, warningsOwned = false, scope }: { issue: KubernetesIssue; changes: KubernetesChange[]; crashes?: KubernetesCrashEvent[]; since: string; until: string; onSelectChange: (change: KubernetesChange) => void; warningsOwned?: boolean; scope?: string }) {
  const byID = new Map(changes.map((change) => [change.id, change]));
  for (const linked of issue.changes ?? []) byID.set(linked.change.id, linked.change);
  return <section aria-label={`Timeline lane ${issue.root.name}`}>
    <ResourceTimelineChart scope={scope} issue={issue} crashes={crashes} changes={[...byID.values()]} since={since} until={until} onSelectChange={onSelectChange} />
    {!warningsOwned && <KubernetesWarnings warnings={issueWarnings(issue)} scope={JSON.stringify([issue.root.uid, issue.root.kind, issue.root.namespace, issue.root.name, issue.rule, since, until])} />}
  </section>;
}

type TimelineMarker = { id: string; at: string; label: string; detail: string; type: "change" | "crash"; change?: KubernetesChange; crash?: KubernetesCrashEvent };
type TimelineResource = KubernetesIssue["root"];
const timelineIdentity = (resource: TimelineResource) => JSON.stringify([resource.kind, resource.namespace ?? "", resource.uid || resource.name]);
const axisClock = (timestamp: number) => new Date(timestamp).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });

export function ResourceTimelineChart({ issue, issues = [], changes, crashes, since, until, onSelectChange, now = Date.now(), scope }: { issue?: KubernetesIssue; issues?: KubernetesIssue[]; changes: KubernetesChange[]; crashes?: KubernetesCrashEvent[]; since: string; until: string; onSelectChange: (change: KubernetesChange) => void; now?: number; scope?: string }) {
  const logs = useBreakLogs();
  const [selectedIDs, setSelectedIDs] = useState<string[] | null>(null);
  const plotRef = useRef<HTMLDivElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const openerRef = useRef<HTMLButtonElement | null>(null);
  const focusRef = useRef<HTMLElement | null>(null);
  const [viewport, setViewport] = useState({ left: 0, width: 0, plotWidth: 0, mobile: false });
  const detailID = useId();
  const start = Date.parse(since);
  const end = Date.parse(until);
  const valid = Number.isFinite(start) && Number.isFinite(end) && end > start;
  const inWindow = (at: number) => valid && Number.isFinite(at) && at >= start && at <= end;
  const position = (at: number) => (at - start) / (end - start) * 100;
  const rows = new Map<string, { resource: TimelineResource; markers: TimelineMarker[] }>();
  const roots = issue ? [issue] : issues;
  for (const root of roots) rows.set(timelineIdentity(root.root), { resource: root.root, markers: [] });
  for (const change of new Map(changes.map((item) => [item.id, item])).values()) {
    if (!inWindow(Date.parse(change.at))) continue;
    const key = timelineIdentity(change);
    if (!rows.has(key)) rows.set(key, { resource: change, markers: [] });
    const description = changeDescription(change);
    const label = change.kind === "ConfigMap" || change.kind === "Secret" ? "changed (content not shown)" : change.fields?.map((field) => `${field.path.split(".").at(-1)} ${field.from || "∅"} → ${field.to || "∅"}`).join(", ") || description;
    rows.get(key)!.markers.push({ id: change.id, at: change.at, label, detail: `${change.kind} ${change.name}: ${description}`, type: "change", change });
  }
  for (const event of crashes ?? []) {
    if (event.type !== "termination" || !inWindow(Date.parse(event.at))) continue;
    const resource = { kind: event.root_kind, namespace: event.namespace, name: event.root_name, uid: event.root_uid };
    const key = timelineIdentity(resource);
    if (!rows.has(key)) rows.set(key, { resource, markers: [] });
    rows.get(key)!.markers.push({ id: event.id, at: event.at, label: `${event.init ? "Init " : ""}${event.container}: ${event.reason || "Terminated"}`, detail: crashObservationDetail(event), type: "crash", crash: event });
  }
  for (const root of crashes === undefined ? roots : []) for (const termination of root.evidence?.terminations ?? []) {
    if (!inWindow(Date.parse(termination.last))) continue;
    const id = JSON.stringify(["termination", timelineIdentity(root.root), terminationKey(termination), termination.last]);
    const markers = rows.get(timelineIdentity(root.root))!.markers;
    if (!markers.some((marker) => marker.id === id)) markers.push({ id, at: termination.last, label: `${termination.init ? "Init " : ""}${termination.reason} ${counted(termination.count, "pod")}`, detail: crashDetail(termination), type: "crash" });
  }
  const broke = Date.parse(issue?.broke_at ?? "");
  const breakVisible = inWindow(broke);
  const step = [60_000, 5 * 60_000, 10 * 60_000, 30 * 60_000, 60 * 60_000, 4 * 60 * 60_000].find((duration) => valid && (end - start) / duration <= 8) ?? (end - start) / 6;
  const firstTick = Math.ceil(start / step) * step;
  const ticks = valid ? Array.from({ length: Math.min(9, Math.max(0, Math.floor((end - firstTick) / step) + 1)) }, (_, index) => firstTick + index * step) : [];
  const windowLeft = Math.max(start, broke - 30 * 60_000);
  const windowRight = Math.min(end, broke + 2 * 60_000);
  const breakRoots = [...new Map(roots.map((root) => [JSON.stringify([timelineIdentity(root.root), root.broke_at]), root])).values()];
  const markersByID = new Map([...rows.values()].flatMap((row) => row.markers).map((marker) => [marker.id, marker]));
  const selected = selectedIDs?.flatMap((id) => markersByID.has(id) ? [markersByID.get(id)!] : []) ?? null;
  const crashPopover = logs?.validIssue && selected?.some((marker) => marker.crash);
  const anchor = openerRef.current?.getBoundingClientRect();
  const popoverRef = useRef<HTMLElement>(null);
  const [popoverHeight, setPopoverHeight] = useState(0);
  // The crash popover is as tall as its crashes and moves up to stay on
  // screen; it scrolls only when the screen itself is too short for them.
  useLayoutEffect(() => {
    const element = popoverRef.current;
    if (element) setPopoverHeight(element.scrollHeight + element.offsetHeight - element.clientHeight);
  }, [crashPopover, selectedIDs, selected?.length, viewport.width]);
  const resetScope = scope ?? JSON.stringify([issue && timelineIdentity(issue.root), end - start]);
  const previousScope = useRef(resetScope);
  const framedScope = useRef<string | null>(null);
  const markerIDs = JSON.stringify([...markersByID.keys()]);
  const restoreFocus = () => {
    const opener = openerRef.current;
    (opener?.isConnected ? opener : plotRef.current)?.focus({ preventScroll: true });
  };
  const closeDetails = () => { setSelectedIDs(null); restoreFocus(); };
  const openDetails = (group: TimelineMarker[], opener: HTMLButtonElement) => {
    openerRef.current = opener;
    setSelectedIDs(group.map((marker) => marker.id));
  };
  useLayoutEffect(() => {
    if (selectedIDs?.length && headingRef.current) headingRef.current.focus({ preventScroll: true });
  }, [selectedIDs]);
  useLayoutEffect(() => {
    const active = document.activeElement;
    const canRestore = !active || active === document.body || !active.isConnected || Boolean(plotRef.current?.parentElement?.contains(active)) || Boolean(headingRef.current?.closest(".resource-timeline-detail")?.contains(active));
    if (previousScope.current !== resetScope) {
      previousScope.current = resetScope;
      if (selectedIDs) {
        setSelectedIDs(null);
        if (canRestore && focusRef.current?.closest(".resource-timeline-detail")) restoreFocus();
      }
    } else if (selectedIDs && !selected?.length) {
      setSelectedIDs(null);
      if (canRestore) restoreFocus();
    }
    if (canRestore && focusRef.current && !focusRef.current.isConnected) plotRef.current?.focus({ preventScroll: true });
  }, [resetScope, selectedIDs, selected?.length, markerIDs]);
  useLayoutEffect(() => {
    const element = plotRef.current;
    if (!element) return;
    const mobile = window.matchMedia?.("(max-width: 640px)").matches ?? false;
    const frame = framedScope.current !== resetScope;
    framedScope.current = resetScope;
    if (mobile && frame && Number.isFinite(broke)) {
      const plotWidth = element.querySelector<HTMLElement>(".resource-timeline-overlay")?.getBoundingClientRect().width ?? 0;
      element.scrollLeft = Math.max(0, (broke - start) / (end - start) * plotWidth - (element.clientWidth - 132) / 2);
    }
    const measure = () => setViewport({ left: element.scrollLeft, width: element.clientWidth, plotWidth: element.querySelector<HTMLElement>(".resource-timeline-overlay")?.getBoundingClientRect().width ?? 0, mobile: window.matchMedia?.("(max-width: 640px)").matches ?? false });
    measure();
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(measure);
    observer?.observe(element);
    return () => observer?.disconnect();
  }, [resetScope, broke, start, end]);
  const mobilePlotWidth = viewport.width - 132;
  const visibleBreak = !viewport.mobile || !viewport.width || position(broke) / 100 * 620 >= viewport.left && position(broke) / 100 * 620 <= viewport.left + mobilePlotWidth;
  // On a phone the popover also stays above the fixed action bar.
  const popoverBottom = window.innerHeight - (viewport.mobile ? 56 : 12);
  const popoverTop = Math.max(12, Math.min((anchor?.bottom ?? 0) + 8, popoverBottom - popoverHeight));
  const captionViewport = viewport.mobile && viewport.width ? { left: viewport.left, width: Math.min(mobilePlotWidth, Math.max(0, viewport.plotWidth - viewport.left)) } : undefined;
  const captionSpace = !logs?.window ? 0 : !viewport.mobile ? 24 : Math.max(56, logWindowCaptionSize(logWindowText(Date.parse(logs.window.from), Date.parse(logs.window.to), Date.parse(logs.issue!.broke_at!)), mobilePlotWidth).height + 4);
  const closeCaptions = breakVisible && inWindow(now) && Math.abs(position(now) - position(broke)) * 6.2 < 74;
  return <div className="resource-timeline" onFocusCapture={(event) => { focusRef.current = event.target; }} onBlurCapture={(event) => { if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) focusRef.current = null; }} onKeyDown={(event) => { if (event.key === "Escape" && selectedIDs) { event.preventDefault(); closeDetails(); } }}>
    {!valid ? <p role="status" className="p-4 text-xs text-ink-300">Time range unknown.</p> : <>
      <div ref={plotRef} className="resource-timeline-scroll" tabIndex={0} role="region" aria-label="Resource timeline chart" data-since={since} data-until={until} data-now={now} onScroll={(event) => { const left = event.currentTarget.scrollLeft; setViewport((current) => ({ ...current, left })); }}>
        <div className="resource-timeline-grid">
          <div className="resource-timeline-head" style={{ height: (closeCaptions ? 44 : 34) + captionSpace }}><div className="resource-timeline-plot">
            {breakVisible && <span className="resource-timeline-break-pill" style={{ left: viewport.mobile && viewport.width ? `clamp(${viewport.left + 44}px, ${position(broke)}%, ${viewport.left + Math.max(44, mobilePlotWidth - 44)}px)` : `clamp(44px, ${position(broke)}%, calc(100% - 44px))` }} title={`Break: ${ruleText(issue!.rule)} ${clock(issue?.broke_at)}`}>{visibleBreak ? `break ${axisClock(broke)}` : position(broke) / 100 * 620 < viewport.left ? "← break" : "break →"}</span>}
            {inWindow(now) && <span className="resource-timeline-now-label" style={{ left: `clamp(14px, ${position(now)}%, calc(100% - 14px))`, top: closeCaptions ? 18 : 0 }}>now</span>}
          </div></div>
          <div className="resource-timeline-body">
            <div className="resource-timeline-overlay" aria-hidden="true">
              {Number.isFinite(broke) && windowRight > windowLeft && <div className="resource-timeline-window" style={{ left: `${position(windowLeft)}%`, width: `${position(windowRight) - position(windowLeft)}%` }}><span>Look here for the cause</span></div>}
              {ticks.map((tick) => <span className="resource-timeline-gridline" key={tick} style={{ left: `${position(tick)}%` }} />)}
              {breakRoots.filter((root) => inWindow(Date.parse(root.broke_at ?? ""))).map((root) => <span key={JSON.stringify([timelineIdentity(root.root), root.broke_at])} className="resource-timeline-break-line" data-at={root.broke_at} data-x={position(Date.parse(root.broke_at!))} style={{ left: `${position(Date.parse(root.broke_at!))}%` }} title={`${root.root.name}: break ${clock(root.broke_at)}`} />)}
              {inWindow(now) && <span className="resource-timeline-now-line" style={{ left: `${position(now)}%` }} />}
            </div>
            {[...rows.entries()].sort(([left, leftRow], [right, rightRow]) => Number(roots.some((root) => timelineIdentity(root.root) === right)) - Number(roots.some((root) => timelineIdentity(root.root) === left)) || leftRow.resource.kind.localeCompare(rightRow.resource.kind) || left.localeCompare(right)).map(([key, row]) => {
              const sorted = row.markers.sort((left, right) => Date.parse(left.at) - Date.parse(right.at) || left.id.localeCompare(right.id));
              const groups: TimelineMarker[][] = [];
              for (const marker of sorted) {
                const last = groups.at(-1);
                if (last && last[0].type === marker.type && position(Date.parse(marker.at)) - position(Date.parse(last[0].at)) < 5) last.push(marker);
                else groups.push([marker]);
              }
              return <div className="resource-timeline-row" key={key} data-resource={key}>
                <div className="resource-timeline-label" title={`${row.resource.kind} ${row.resource.name}, ${row.resource.namespace || "Cluster scope"}`}><strong>{row.resource.kind === "HorizontalPodAutoscaler" ? "HPA" : row.resource.kind} {row.resource.name}</strong><span>{row.resource.namespace || "Cluster scope"}</span></div>
                <div className="resource-timeline-plot">
                  {groups.map((group, groupIndex) => {
                    const crash = group[0].type === "crash";
                    const anchor = position(Date.parse(crash ? group.at(-1)!.at : group[0].at));
                    const previous = groups[groupIndex - 1];
                    const next = groups[groupIndex + 1];
                    const previousAnchor = previous ? position(Date.parse(previous.at(-1)!.at)) : 0;
                    const nextAnchor = next ? position(Date.parse(next[0].at)) : 100;
                    const budget = crash ? (next?.[0].type === "change" ? (nextAnchor - anchor) / 2 : nextAnchor - anchor) : anchor - (previous?.[0].type === "crash" ? (previousAnchor + anchor) / 2 : previousAnchor);
                    // The label button's name starts from the text it shows, so speech input
                    // can name it; a group also lists every event behind it.
                    const shown = crash ? group.map((marker) => marker.label).join(", ") : `${group[0].label}${group.length > 1 ? ` +${group.length - 1}` : ""}`;
                    return <div key={group[0].id}>
                      {group.map((marker, index) => <button key={marker.id} type="button" data-event-id={marker.id} data-at={marker.at} data-x={position(Date.parse(marker.at))} data-marker={marker.type} className={`resource-timeline-marker resource-timeline-${marker.type}`} style={{ left: `${position(Date.parse(marker.at))}%`, top: `${group.length >= 3 ? Math.min(index, 2) * 9 : 10 + index * 7}px`, display: index > 2 ? "none" : undefined }} aria-label={`${marker.detail} at ${clock(marker.at)}`} title={`${marker.detail} at ${clock(marker.at)}`} aria-expanded={selected?.some((item) => item.id === marker.id) ?? false} aria-controls={selected?.length ? detailID : undefined} onClick={(event) => openDetails(group, event.currentTarget)}><span aria-hidden="true">{marker.type === "crash" ? "×" : ""}</span></button>)}
                      <button type="button" className={`resource-timeline-event-label ${crash ? "resource-timeline-crash-label text-sev-critical" : group[0].change?.kind === "ConfigMap" || group[0].change?.kind === "Secret" ? "resource-timeline-config-label text-ink-200" : "text-ink-200"}`} style={{ left: `${anchor}%`, maxWidth: `min(220px, max(0px, ${budget}% - 18px))` }} onClick={(event) => openDetails(group, event.currentTarget)} title={group.map((marker) => marker.detail).join("; ")} aria-label={group.length > 1 ? `${shown}, ${group.length} events: ${group.map((marker) => marker.detail).join("; ")}` : `Show event details: ${shown}`}>{shown}</button>
                    </div>;
                  })}
                </div>
              </div>;
            })}
            {rows.size === 0 && <p className="p-4 text-xs text-ink-400">No changes, breaks or crashes in this time range.</p>}
            <BreakLogRateStrip since={since} until={until} />
            <LogWindowBracket since={since} until={until} captionViewport={captionViewport} />
          </div>
          <div className="resource-timeline-axis"><div className="resource-timeline-plot">{ticks.map((tick) => <time key={tick} dateTime={new Date(tick).toISOString()} style={{ left: `${position(tick)}%` }}>{axisClock(tick)}</time>)}</div></div>
        </div>
      </div>
      <div className="resource-timeline-legend" aria-label="Timeline legend"><span><i className="resource-timeline-dot" />change</span><span><i className="resource-timeline-break-key" />break</span><span><i className="resource-timeline-crash-key">×</i>crash (termination)</span><span><i className="resource-timeline-now-key" />now</span><span><i className="resource-timeline-window-key" />30 minutes before to 2 minutes after the break</span></div>
      {crashes === undefined && roots.some((root) => root.evidence?.partial) && <p role="status" className="flex items-center gap-1 px-3 text-xs text-sev-warning"><TriangleAlert size={12} aria-hidden="true" />Some crash details are missing</p>}
      {breakRoots.map((root) => <span key={JSON.stringify([timelineIdentity(root.root), root.broke_at])} className="sr-only">Break: {ruleText(root.rule)}{root.broke_at && <time dateTime={root.broke_at}>{clock(root.broke_at)}</time>}</span>)}
      {!!selected?.length && !crashPopover && <section id={detailID} aria-label="Timeline event details" className="resource-timeline-detail"><button type="button" className="btn-icon float-right" aria-label="Close event details" title="Close event details" onClick={closeDetails}><X size={14} aria-hidden="true" /></button><h3 ref={headingRef} tabIndex={-1} className="sr-only">Timeline event details</h3>{selected.map((marker) => <div key={marker.id} className="mb-2 break-words"><p>{marker.detail}</p><time dateTime={marker.at} className="font-mono text-ink-400">{clock(marker.at)}</time>{marker.change && <button type="button" className="ml-3 text-link" onClick={() => marker.change && onSelectChange(marker.change)}>Open resource</button>}</div>)}</section>}
      {crashPopover && createPortal(<section ref={popoverRef} id={detailID} aria-label="Timeline event details" className="resource-timeline-detail fixed z-overlay !mt-0 w-80 max-w-[calc(100vw-1.5rem)] shadow-overlay" style={{ left: Math.max(12, Math.min(anchor?.left ?? 12, window.innerWidth - 332)), top: popoverTop, maxHeight: Math.max(0, popoverBottom - popoverTop) }}><button type="button" className="btn-icon float-right" aria-label="Close event details" title="Close event details" onClick={closeDetails}><X size={14} /></button><h3 ref={headingRef} tabIndex={-1} className="sr-only">Timeline event details</h3>{selected?.map((marker) => marker.crash && <section aria-label="Crash log actions" key={marker.id} className="mb-3 space-y-2 text-xs"><p className="font-semibold text-ink-50">{marker.crash.container} {marker.crash.reason || "Terminated"}, exit {marker.crash.exit_code}</p><span className="pill max-w-full break-all whitespace-normal font-mono">{marker.crash.pod}</span><time dateTime={marker.at} className="block font-mono text-ink-300">{clock(marker.at)}</time><p className="text-ink-300">Previous container logs end at this crash</p><div className="flex flex-wrap gap-3"><button type="button" className="btn btn-primary" onClick={() => { logs.beforeCrash(marker.crash!); closeDetails(); }}>Logs before crash</button><button type="button" className="text-link" onClick={() => logs.openPod(marker.crash!.pod, marker.crash!.pod_uid, undefined, marker.crash!.namespace)}>Open pod</button></div></section>)}</section>, document.body)}
    </>}
  </div>;
}

function crashStatus(event: KubernetesCrashEvent) {
  return event.type === "termination"
    ? `${event.reason || "Terminated"}, exit ${event.exit_code}${event.signal ? `, signal ${event.signal}` : ""}${event.exit_code === 137 ? ", which often means it ran out of memory" : ""}`
    : event.waiting_reason || "Container status changed";
}

function crashObservationDetail(event: KubernetesCrashEvent) {
  return `${event.cluster} / ${event.namespace} / ${event.root_kind} ${event.root_name} / Pod ${event.pod} / ${event.init ? "Init " : ""}container ${event.container}: ${crashStatus(event)}; ${restartsText(event.restart_count)}`;
}

/** One label/value row of a crash observation. Names and IDs are mono, cut to one line, with the full value in the tooltip. */
function CrashFact({ label, value, mono = false, children }: { label: string; value?: string; mono?: boolean; children?: ReactNode }) {
  return <div className="grid gap-x-3 gap-y-0.5 py-1 sm:grid-cols-[11rem_minmax(0,1fr)]">
    <dt className="text-ink-400">{label}</dt>
    <dd className={`m-0 min-w-0 text-ink-100 ${mono ? "truncate font-mono" : ""}`} title={mono ? value : undefined}>{children ?? value}</dd>
  </div>;
}

function CrashFacts({ event }: { event: KubernetesCrashEvent }) {
  // Starts under the summary's reason column (chevron 0.75rem + 0.75rem gap), so labels sit under reasons and values under pods.
  return <div className="pb-2 pl-6">
    {event.ancestry_partial && <p className="py-1 text-sev-warning">The workload that owns this Pod is not fully known.</p>}
    <dl className="m-0">
      <CrashFact label="Cluster" value={event.cluster} mono />
      <CrashFact label="Namespace" value={event.namespace} mono />
      {!(event.root_uid && event.root_uid === event.pod_uid) && <CrashFact label={event.root_kind || "Owner"} value={event.root_name} mono />}
      <CrashFact label="Pod" value={event.pod} mono />
      <CrashFact label={event.init ? "Init container" : "Container"} value={event.container} mono />
      <CrashFact label="Reason" value={crashStatus(event)} />
      <CrashFact label="Restarts since the Pod was created"><span className="tabular-nums">{event.restart_count.toLocaleString()}</span></CrashFact>
      <CrashFact label="Event time"><time dateTime={event.at}>{journalTime(event.at)}</time> <span className="text-ink-400">{event.time_source === "finished_at" ? "when it stopped" : "when Versus saw it"}</span></CrashFact>
      <CrashFact label="Seen by Versus"><time dateTime={event.observed_at}>{journalTime(event.observed_at)}</time></CrashFact>
      <CrashFact label="Workload UID" value={event.root_uid} mono />
      <CrashFact label="Pod UID" value={event.pod_uid} mono />
      <CrashFact label="Record ID" value={event.id} mono />
    </dl>
  </div>;
}

const journalTime = (value: string) => Number.isFinite(Date.parse(value)) && !value.startsWith("0001-") ? dateTimeLabel(value) : "unavailable";

export function CrashJournal({ journal, reasons = [] }: { journal: ReturnType<typeof useKubernetesCrashes>; reasons?: ReactNode[] }) {
  const page = journal.data;
  const podCoverage = page?.coverage?.Pod;
  const windowLimited = page?.limitations?.some((limitation) =>
    ["journal_not_started_for_full_window", "outside_retention", "journal_commit_failed"].includes(limitation),
  );
  // Baseline polling caveats apply to every page; ambiguity needs an actual observation.
  const ambiguousEvidence = page?.items.some((event) =>
    event.ancestry_partial || event.type === "termination" && event.time_source !== "finished_at",
  );
  const incomplete = page && (!podCoverage || !Number.isFinite(Date.parse(podCoverage.from)) || !Number.isFinite(Date.parse(podCoverage.to)) || Date.parse(podCoverage.from) > Date.parse(page.since) || Date.parse(podCoverage.to) < Date.parse(page.until) || page.sync.state !== "ready" || page.sync.partial || page.capture.mode !== "continuous" || page.capture.behind || page.gaps?.length || page.capture_gaps?.length || windowLimited || ambiguousEvidence);
  return <section aria-label="Crashes" className="min-w-0 border-t border-ink-700 text-xs">
    <header className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-3"><h3 className="font-semibold text-ink-100">Crashes</h3>{page && <span className="text-ink-300">{page.count_unknown ? "Count unknown" : counted(page.crash_count ?? page.items.filter((event) => event.type === "termination").length, "crash", page.count_capped)}</span>}<CoverageMarker reasons={[...reasons, ...(incomplete ? ["Crashes are missing for part of this time range"] : [])]} /></header>
    {page && ("incomplete_range" in page && page.incomplete_range || page.next) && <p role="status" className="px-4 pb-3 text-sev-warning">Not every crash in this range is shown. Choose a shorter range to see the rest.</p>}
    {journal.isPending && <p role="status" className="px-4 pb-3">Loading crashes...</p>}
    {journal.isError && <p role="alert" className="px-4 pb-3 text-sev-warning">Could not load the crashes.<button type="button" className="ml-2 text-link underline" onClick={() => void journal.refetch()}>Retry</button></p>}
    {page && <>
      <details className="px-4 pb-3 text-ink-400 [overflow-wrap:anywhere]"><summary className="cursor-pointer text-link">Time range</summary>
      <div className="space-y-1 pt-2" aria-label="Crash time range">
        <p>Window: {journalTime(page.since)} – {journalTime(page.until)}</p>
        <p>Recording since: {journalTime(page.started_at)}</p>
      </div></details>
      {!page.items.length && <p role="status" className="px-4 pb-3 text-ink-300">No crashes in this range.</p>}
      <ul className="max-h-96 divide-y divide-ink-700 overflow-y-auto" aria-label="Crash list">{page.items.map((event) => {
        const reason = event.type === "termination" ? event.reason || "Terminated" : event.waiting_reason || "Status change";
        const container = `${event.init ? "Init " : ""}${event.container}`;
        return <li key={event.id} className="min-w-0 px-4 py-1.5">
        {/* The summary is a plain block holding its own grid row: a truncating span directly inside a grid or flex <summary> paints no "…" in Chromium.
            Every row uses the same column template on the same list width, so the columns line up from row to row.
            Phone: reason and time, then pod, then container, each on its own line. */}
        <details className="group"><summary className="block min-w-0 cursor-pointer list-none py-1 text-ink-200 [&::-webkit-details-marker]:hidden">
          <span className="grid min-w-0 grid-cols-[0.75rem_minmax(0,1fr)_auto] items-center gap-x-3 gap-y-0.5 sm:grid-cols-[0.75rem_11rem_minmax(0,3fr)_minmax(0,2fr)_14rem]" data-crash-summary-row>
          <ChevronRight size={12} className="col-start-1 row-start-1 shrink-0 text-ink-400 transition-transform group-open:rotate-90" aria-hidden="true" />
          <span className="col-start-2 row-start-1 min-w-0 truncate font-semibold text-ink-50" title={reason} data-crash-cell="reason">{reason}</span>
          {/* One text run in a block box inside a clipping grid cell, so the browser paints "…" where it cuts the path. */}
          <span className="col-span-2 col-start-2 row-start-2 min-w-0 max-w-full overflow-hidden select-text sm:col-span-1 sm:col-start-3 sm:row-start-1" data-crash-pod-clip data-crash-cell="pod"><span className="block min-w-0 truncate font-mono" title={`${event.namespace}/${event.pod}`} data-crash-pod>{`${event.namespace}/${event.pod}`}</span></span>
          <span className="col-span-2 col-start-2 row-start-3 min-w-0 truncate font-mono text-ink-300 sm:col-span-1 sm:col-start-4 sm:row-start-1" title={event.init ? `Init container ${event.container}` : event.container} data-crash-cell="container">{container}</span>
          <span className="col-start-3 row-start-1 min-w-0 truncate whitespace-nowrap text-right tabular-nums text-ink-400 sm:col-start-5" title={`Seen ${journalTime(event.observed_at)}`} data-crash-cell="observed">Seen <time dateTime={event.observed_at} className="text-ink-200">{journalTime(event.observed_at)}</time></span>
          {event.time_source === "finished_at" && (Date.parse(event.at) < Date.parse(page.since) || Date.parse(event.at) > Date.parse(page.until)) && <span className="col-span-2 col-start-2 row-start-4 min-w-0 text-sev-warning sm:col-span-3 sm:col-start-3 sm:row-start-2">It stopped outside this time range</span>}
          </span>
        </summary>
          <CrashFacts event={event} />
        </details>
      </li>;
      })}</ul>
    </>}
  </section>;
}

function lead(seconds: number) {
  const duration = Math.abs(seconds) >= 60 ? `${Math.round(Math.abs(seconds) / 60)} m` : `${Math.abs(seconds)} s`;
  return seconds === 0 ? "at break" : `${duration} ${seconds > 0 ? "before" : "after"}`;
}

export function BreakRow({ issue, resource, onSelectResource, collapsed = false, clusterId, warningScope = "", sourceSync, sourceFailures, warningsOwned = false }: { issue: KubernetesIssue; resource: KubernetesResource | null; onSelectResource: (resource: KubernetesResource, drawerTab?: "timeline" | "logs") => void; collapsed?: boolean; clusterId?: string; warningScope?: string; sourceSync?: KubernetesChangesPage["sync"]; sourceFailures?: readonly unknown[] | null; warningsOwned?: boolean }) {
  const { client, cluster, key } = useKubernetesCluster();
  const cache = useQueryClient();
  const navigate = useNavigate();
  const [expanded, setExpanded] = useState(!collapsed);
  const [evidenceScope, setEvidenceScope] = useState<string | null>(null);
  const enrichment = useKubernetesQuery({ queryKey: ["kubernetes-issues", "root", issue.root.namespace ?? "", issue.root.uid], queryFn: () => client.kubernetesIssues({ root_uid: issue.root.uid, include: "changes", namespace: issue.root.namespace }), enabled: collapsed && expanded && Boolean(issue.root.uid), staleTime: 30_000, retry: false, refetchInterval: (query) => query.state.data?.sync.pending?.length ? 5000 : false });
  const denied = enrichment.error instanceof ApiError && [401, 403, 404].includes(enrichment.error.status);
  const detail = collapsed ? denied ? undefined : enrichment.data?.items.find((item) => item.root.uid === issue.root.uid && item.rule === issue.rule) ?? enrichment.data?.items.find((item) => item.root.uid === issue.root.uid) : issue;
  const changes = [...(detail?.changes ?? [])].sort((left, right) => Date.parse(right.change.at) - Date.parse(left.change.at));
  const timeline = () => {
    const query = new URLSearchParams(window.location.search);
    query.set("view", "timeline");
    query.delete("logs_from");
    query.delete("logs_to");
    query.delete("logs_mode");
    query.delete("logs_pod");
    query.delete("logs_container");
    query.delete("r");
    query.delete("tab");
    if (issue.root.uid) query.set("root_uid", issue.root.uid);
    if (issue.root.namespace) query.set("namespace", issue.root.namespace);
    else query.delete("namespace");
    if (issue.broke_at) query.set("center", issue.broke_at);
    else query.delete("center");
    if (issue.occurrence_id) query.set("occurrence_id", issue.occurrence_id);
    else query.delete("occurrence_id");
    query.delete("crash_id");
    cache.setQueryData(key("break-seed", issue.root.uid, issue.root.namespace ?? "", issue.occurrence_id, issue.broke_at), issue);
    navigate(`/agent/kubernetes?${query}`);
  };
  const investigate = () => {
    if (!resource) return;
    const query = new URLSearchParams({ provider: "kubernetes", cluster: cluster ?? clusterId ?? changes[0]?.change.cluster ?? "", resource_id: resource.resource_id, name: resource.name, include_changes: "true" });
    if (resource.namespace) query.set("namespace", resource.namespace);
    if (issue.root.uid) query.set("uid", issue.root.uid);
    navigate(`/agent/chat?${query}`);
  };
  const id = useId();
  const evidenceID = useId();
  const scope = JSON.stringify([cluster ?? clusterId, issue.root.uid, issue.root.kind, issue.root.namespace, issue.root.name, issue.rule, warningScope]);
  if (evidenceScope !== null && (evidenceScope !== scope || denied)) setEvidenceScope(null);
  const evidence = denied ? undefined : detail?.evidence ?? issue.evidence;
  const pills = evidence ? evidencePills(evidence) : [];
  const allEvidence = expanded && evidenceScope === scope;
  const warnings = issueWarnings(denied ? issue : detail ?? issue);
  if (evidence?.partial) warnings.push({ id: "crash-capture", content: "Some crash details could not be saved" });
  if (denied) warnings.push({ id: "root-history-unavailable", content: "Break history unavailable" });
  // The row's own coverage caveats come from the list page itself, so they
  // travel with the collapsed row without touching enrichment. Crash and
  // root-read caveats stay in the expanded body, where their source is shown.
  const rowWarnings = collapsed ? issueWarnings(issue) : warnings;
  const settledSource = settledSync(sourceSync, sourceFailures);
  const sync = settledSync(collapsed ? enrichment.data?.sync : sourceSync, collapsed ? enrichment.data?.partial_failures : undefined);
  // Evidence kinds still loading leave history incomplete; that is not a
  // coverage failure, so say so instead of hedging about available evidence.
  const loadingEvidence = !denied && evidenceLoading(detail?.pending, collapsed ? enrichment.data?.sync.pending : undefined);
  const complete = settledSource?.state === "ready" && !settledSource.partial && sync?.state === "ready" && !sync.partial && !enrichment.isError && !enrichment.data?.truncated && !enrichment.data?.partial_failures?.length;
  const more = Math.max(0, changes.length - 1) + (detail?.more_changes ?? 0);
  // The body follows the answer it shows: the list row on the Overview, the
  // root read once an Issues row is opened.
  const changesPartial = Boolean(detail?.changes_partial);
  const rowButton = "btn h-8 w-8 shrink-0 justify-center px-0 py-0 sm:w-auto sm:px-2.5";
  return <article aria-label={`${issue.root.kind} ${issue.root.name}`} className={`relative min-w-0 border-l-2 px-3 py-1 sm:px-4 sm:py-3 ${issue.severity === "critical" ? "border-l-sev-critical-solid" : "border-l-sev-warn-solid"}`}>
    <div data-issue-row className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs lg:flex-nowrap">
      {collapsed && <button type="button" aria-expanded={expanded} aria-controls={id} aria-label={`${expanded ? "Collapse" : "Expand"} ${issue.root.name}`} title={`${expanded ? "Collapse" : "Expand"} issue`} className="btn-icon shrink-0" onClick={() => { setExpanded((value) => !value); setEvidenceScope(null); }}>{expanded ? <ChevronDown size={14} aria-hidden="true" /> : <ChevronRight size={14} aria-hidden="true" />}</button>}
      {/* Until the row fits on one line (lg), the severity, kind and name take
          a full line of their own: squeezed beside the reason, the group was
          narrower than its pills, which then ran under the reason, and the
          name was cut to a few letters. The name still truncates when it is
          longer than the line, with the full name in its title. */}
      <div data-issue-head className="flex min-w-0 basis-full flex-wrap items-center gap-x-1 gap-y-1 sm:gap-x-2 lg:flex-1 lg:basis-0">
        <span className={`pill shrink-0 ${issue.severity === "critical" ? `pill-bad ${criticalPillText}` : issue.severity === "warning" ? `pill-warn ${warningPillText}` : "pill-accent"}`}>{issue.severity}</span>
        <span className="pill shrink-0 text-2xs text-ink-200">{issue.root.kind}</span>
        <button type="button" data-issue-subject disabled={!resource} onClick={() => resource && onSelectResource(resource)} className="min-w-0 max-w-full truncate text-left text-xs font-semibold text-link" title={`${issue.root.namespace ? `${issue.root.namespace}/` : ""}${issue.root.name}`} aria-label={`Open resource ${issue.root.namespace ? `${issue.root.namespace}/` : ""}${issue.root.name}`}>{issue.root.namespace ? `${issue.root.namespace}/` : ""}{issue.root.name}</button>
      </div>
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-ink-300"><span title={ruleDetail(issue.rule)}>{ruleText(issue.rule)}</span><span>{affectedText(issue)}</span><IssueRowTime issue={issue} historyUnavailable={breakHistoryUnavailable(sourceFailures)} />{!warningsOwned && <KubernetesWarnings warnings={rowWarnings} scope={JSON.stringify([cluster ?? clusterId, issue.root.uid, issue.root.kind, issue.root.namespace, issue.root.name, issue.rule, warningScope, denied])} />}</div>
      <div className="ml-auto flex shrink-0 items-center gap-1">
        {resource && <ResourceLogsButton resource={resource} onSelect={onSelectResource} label={issue.root.name} />}
        <button type="button" data-row-action className={rowButton} aria-label={`Timeline for ${issue.root.name}`} title="Timeline" onClick={timeline}><History size={14} aria-hidden="true" /><span className="hidden sm:inline">Timeline</span></button>
        <button type="button" data-row-action className={`${rowButton} ${primaryRowButton}`} aria-label={`Investigate ${issue.root.name}`} title="Investigate" disabled={!resource} onClick={investigate}><Activity size={14} aria-hidden="true" /><span className="hidden sm:inline">Investigate</span></button>
      </div>
    </div>
    <div id={id} hidden={!expanded} className="mt-1 space-y-1 text-xs sm:mt-2 sm:pl-[4.5rem]">
      {expanded && <>
      {collapsed && issue.root.uid && enrichment.isPending && <p role="status" className="text-ink-300">Loading root history…</p>}
      {collapsed && enrichment.isError && <p role="status" className="text-sev-warning">Break history unavailable.<button type="button" className="ml-2 text-link underline" onClick={() => void enrichment.refetch()}>Retry</button></p>}
      {collapsed && !issue.root.uid && <p className="text-ink-300">Break history unavailable.</p>}
      {/* The lines share their columns, and the time column always has room
          for a date, so today's and earlier changes line up across issues. */}
      {changes.length > 0 && <div data-change-lines className="gap-x-3 gap-y-1 sm:grid sm:grid-cols-[minmax(0,1fr)_6rem_minmax(7.5rem,max-content)]">
        {changes.map((item, index) => <div key={item.change.id} className={`grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-start gap-x-3 sm:col-span-3 sm:grid-cols-subgrid ${index > 0 ? "hidden sm:grid" : ""}`}><span className="min-w-0 break-words text-ink-200"><span className="text-ink-300">{item.change.kind} </span>{item.change.name} <span className="font-mono">{changeDescription(item.change)}</span></span><span className="col-span-2 col-start-1 row-start-2 flex flex-wrap items-center gap-x-3 text-ink-300 sm:col-span-1 sm:col-start-2 sm:row-start-1">{lead(item.lead_seconds)}{index === 0 && more > 0 && <button type="button" className="min-h-6 text-link sm:hidden" onClick={timeline}>+{more} more changes</button>}</span><time className="col-start-2 row-start-1 whitespace-nowrap text-right font-mono text-ink-300 sm:col-start-3" dateTime={item.change.at}>{clock(item.change.at)}</time></div>)}
      </div>}
      {(detail?.more_changes ?? 0) > 0 && <button type="button" onClick={timeline} className={`${changes.length ? "hidden sm:block" : ""} text-link`}>+{detail?.more_changes} more changes</button>}
      {loadingEvidence && <KubernetesPendingNote label="Loading" />}
      {/* Rows the server listed with only part of their changes keep every
          change it did read, and say the rest is missing. */}
      {changesPartial && changes.length > 0 && <p data-changes-partial className="text-ink-300">{changesNotLoaded}</p>}
      {detail && changes.length === 0 && !loadingEvidence && <p data-changes-partial={changesPartial || undefined} className="text-ink-300">{detail.history_truncated || changesPartial ? changesNotLoaded : complete && detail.history === "complete" && !detail.gaps?.length && !detail.partial ? detail.untracked?.length ? "No recorded change in tracked resources." : "No change on it, its config or its nodes" : "No recorded change"}</p>}
      {collapsed && issue.examples?.length ? <p className="text-ink-300">Examples: {issue.examples.map((item) => item.name).join(", ")}</p> : null}
      </>}
    </div>
    {evidence && <div className={`mt-1 flex min-w-0 flex-wrap items-center gap-1.5 text-xs ${collapsed ? "pl-7" : "sm:pl-[4.5rem]"} ${expanded ? "" : "sm:hidden"}`} aria-label="Crashes">
      {pills.slice(0, 3).map((pill) => <span className={`pill pill-${pill.tone} ${pillToneText(pill.tone)} min-w-0 max-w-full whitespace-normal [overflow-wrap:anywhere]`} key={pill.key}>{pill.text}</span>)}
      <div id={evidenceID} className={allEvidence ? "contents" : "hidden sm:contents"}>{pills.slice(3).map((pill) => <span className={`pill pill-${pill.tone} ${pillToneText(pill.tone)} min-w-0 max-w-full whitespace-normal [overflow-wrap:anywhere]`} key={pill.key}>{pill.text}</span>)}</div>
      {pills.length > 3 && <button type="button" className="inline-flex min-h-8 items-center gap-1 text-link sm:hidden" aria-expanded={allEvidence} aria-controls={evidenceID} aria-label={allEvidence ? `Show fewer details for ${issue.root.name}` : `+${pills.length - 3} more details for ${issue.root.name}`} onClick={() => { setExpanded(true); setEvidenceScope(allEvidence ? null : scope); }}><ChevronDown size={14} aria-hidden="true" className={allEvidence ? "rotate-180" : ""} />{allEvidence ? "Show less" : `+${pills.length - 3} more`}</button>}
      {evidence.restarts !== undefined && <span className="text-ink-300">{restartsText(evidence.restarts, 2)}</span>}
      <span className="min-w-0 [overflow-wrap:anywhere] text-ink-300">{warningSummary(evidence)}</span>
      {expanded && <span className="ml-auto hidden whitespace-nowrap text-right font-mono text-ink-300 sm:inline">{range(evidence.from, evidence.to)}</span>}
    </div>}
    {expanded && detail?.evidence && <div className={`mt-1 flex justify-end text-xs sm:hidden ${collapsed ? "pl-7" : ""}`}><span className="whitespace-nowrap text-right font-mono text-ink-300">{range(detail.evidence.from, detail.evidence.to)}</span></div>}
  </article>;
}

/** How often the Overview card refreshes by itself. */
const overviewRefreshMs = 30_000;

/**
 * A count still being read. The shimmer is a run of invisible digits in the
 * number's own font, so it takes the line the number will take and nothing
 * moves when the answer lands. Screen readers hear "Loading".
 */
export function CountSkeleton() {
  return <span data-count-state="loading" className="sk inline-block align-bottom"><span aria-hidden="true" className="invisible">000</span><span className="sr-only">Loading</span></span>;
}

/** Room for the capped-intervals caption: two lines on a phone, one above. */
const bucketCaptionSpace = "min-h-[1.75rem] sm:min-h-[0.875rem]";

/** The most issue rows the Overview shows; the read asks for this many. */
const overviewIssueRows = 5;

/**
 * The rows area's height while the issue answer is on its way, for each row
 * count it expects: one typical Overview row (its pills, a change and its
 * evidence line) is about 12 rem on a phone and 7 rem from the small
 * breakpoint up. Once the rows land the area takes their own height.
 */
const issueRowsReserve: Record<number, string> = {
  1: "h-[12rem] sm:h-[7rem]",
  2: "h-[24rem] sm:h-[14rem]",
  3: "h-[36rem] sm:h-[21rem]",
  4: "h-[48rem] sm:h-[28rem]",
  5: "h-[60rem] sm:h-[35rem]",
};

/** Landed rows grow to their content up to this; taller rows scroll inside. */
const issueRowsMax = "max-h-[75rem] sm:max-h-[55rem]";

/** Undefined while the count is being read; otherwise the words to show. */
type CountText = string | undefined;

export function TimelineCard({ onOpenChanges, changes, changesLoading = false, changesAsOf, changesError, onRetryChanges, windowEnd, clusterId, onSelectView, onSelectResource, resourceFor, warningsOwned = false, historyOff = false }: { changes?: KubernetesChangesPage; /** The change read has not answered yet (or the server is still checking access). */ changesLoading?: boolean; changesAsOf?: number; /** Why the last changes refresh failed, when it did. */ changesError?: unknown; onRetryChanges?: () => void; windowEnd: number; clusterId: string; onSelectView: (view: "issues" | "timeline") => void; onSelectResource: (resource: KubernetesResource) => void; resourceFor: (issue: KubernetesIssue) => KubernetesResource | null; warningsOwned?: boolean; /** No history is kept for this connector identity. */ historyOff?: boolean; /** Opens the Timeline on the window the change count covers; without it, the plain Timeline. */ onOpenChanges?: () => void }) {
  const { cluster: scope } = useKubernetesCluster();
  const issues = useBrokenIssues();
  // The server is still checking access to stored data (warming, or an
  // authority it could not establish yet): a wait, not a failure or a denial.
  const issuesWarming = kubernetesCheckingAccess(issues.error);
  const blocked = !issuesWarming && issues.error instanceof ApiError && [401, 403].includes(issues.error.status);
  const data = blocked || !issues.data ? undefined : { ...issues.data, sync: settledSync(issues.data.sync, issues.data.partial_failures) ?? issues.data.sync };
  // An answer still on its first sync has nothing to show yet: still loading.
  // A retry in flight after a failed answer is loading too, here and in
  // Cluster health alike, so the two never disagree about the same read.
  const issuesLoading = !data && !blocked && (issues.isPending || issues.isFetching || issues.retrying || issuesWarming || issues.unpublished);
  const issuesFailed = issues.isError && !issuesWarming && !((issues.isFetching || issues.retrying) && !issues.data);
  const lastGoodTotal = useRef<{ scope?: string; value: number }>();
  // A partial answer caused only by this identity's by-design namespace gap
  // still counts what it read; "Unknown" is kept for data that is unavailable.
  const access = useKubernetesNamespaceAccess();
  const countPublished = data && countsKnown(access, data);
  if (blocked) lastGoodTotal.current = undefined;
  else if (countPublished && data.broken?.total !== undefined) lastGoodTotal.current = { scope, value: data.broken.total };
  const brokenTotal = countPublished ? data.broken?.total
    : data?.broken?.total ? data.broken.total : lastGoodTotal.current?.scope === scope ? lastGoodTotal.current?.value : undefined;
  // Three states for each count: loading until an answer, then the number,
  // and "Unknown" only when an answer or a failure says so.
  const brokenText: CountText = data ? brokenTotal === undefined ? "Unknown" : overviewCount(brokenTotal, data.count_capped)
    : issuesLoading ? undefined : "Unknown";
  const changeText: CountText = historyOff ? "Off"
    : changes ? changePageCount(changes)?.text ?? "Unknown"
    : changesLoading ? undefined : "Unknown";
  const asOf = changesAsOf || (issuesFailed && data ? issues.dataUpdatedAt : undefined);
  const warnings = timelineWarnings(data, changes);
  if (data && (issuesFailed || data.sync.state === "stale")) warnings.push({ id: "break-stale", content: "Break details may be out of date." });
  // The server counts each five-minute interval itself; null marks one it did
  // not count in full. An older server sends no counts, and the bars are then
  // drawn from the page's own rows.
  const serverBuckets = Array.isArray(changes?.buckets) && changes.buckets.length === 12
    && changes.buckets.every((value) => value === null || Number.isSafeInteger(value) && value >= 0);
  const buckets: Array<number | null> = serverBuckets ? changes!.buckets! : Array.from({ length: 12 }, () => 0);
  if (!serverBuckets) for (const change of changes?.items ?? []) {
    const offset = windowEnd - Date.parse(change.at);
    const index = 11 - Math.floor(offset / 300_000);
    if (offset >= 0 && index >= 0 && index < 12) buckets[index] = (buckets[index] ?? 0) + 1;
  }
  const peak = Math.max(1, ...buckets.map((value) => value ?? 0));
  const uncounted = buckets.filter((value) => value === null).length;
  // The caption saying some intervals were not counted in full has its own
  // line in the tile from the first paint (two short lines on a phone, one
  // from the small breakpoint up), so the tile keeps its height whether or
  // not the answer turns out to be capped.
  const bucketsCapped = !historyOff && Boolean(changes?.buckets_capped || uncounted);
  const showBucketCaption = !historyOff;
  const activityLabel = `Change activity in twelve five-minute intervals${uncounted ? `; ${uncounted} ${uncounted === 1 ? "interval" : "intervals"} not counted in full` : ""}`;
  const warmingNow = issuesWarming && !data;
  // How many rows the rows area holds: the rows of the answer, or while it is
  // on its way the rows an earlier answer in this tab counted, else the most
  // the Overview asks for.
  const earlier = lastGoodTotal.current;
  const earlierTotal = earlier && earlier.scope === scope ? earlier.value : undefined;
  const rowSlots = data ? Math.min(overviewIssueRows, data.items.length) : issuesLoading ? Math.min(overviewIssueRows, earlierTotal ?? overviewIssueRows) : 0;
  const reserveMore = earlierTotal === undefined || earlierTotal > overviewIssueRows;
  // One polite sentence for the counts, so a screen reader hears each state
  // change once (loading, then the numbers) and never a ticking age.
  const spoken = warmingNow ? "Checking access to stored data…"
    : `Broken: ${brokenText ?? "Loading"}. Changes in 60 min: ${changeText ?? "Loading"}.`;
  const count = (text: CountText) => text === undefined ? <CountSkeleton /> : text;
  return <section aria-label="Break timeline" className="card min-w-0 overflow-hidden">
    {asOf && <p role="status" data-refresh-failure className="px-4 py-2 text-xs text-sev-warning-text">{refreshFailureLabel(changesAsOf ? changesError : issues.error, asOf, overviewRefreshMs)} <button type="button" className="text-link" onClick={() => { if (changesAsOf) onRetryChanges?.(); if (issues.isError) void issues.refetch(); }}>Try again</button></p>}
    <KubernetesHistorySaveNotice pages={[changes]} className="px-4 py-2" />
    <header className="card-header !py-2 sm:!py-3"><h2 className="card-title flex items-center gap-2"><History size={15} aria-hidden="true" />Timeline</h2><button type="button" className="flex items-center gap-2 text-xs text-link" onClick={() => onSelectView("timeline")}>Full timeline<ArrowRight size={13} aria-hidden="true" /></button></header>
    {historyOff && <KubernetesHistoryOffNotice className="border-b border-ink-700 px-4 py-2 !text-xs" />}
    {(data || issuesLoading) && <div className="grid grid-cols-2 gap-2 border-b border-ink-700 px-2 py-1 sm:p-3 [&>button]:py-1.5 sm:[&>button]:py-2 [&_strong]:leading-none sm:[&_strong]:leading-7 [&_button>span:nth-child(2)]:mt-0 sm:[&_button>span:nth-child(2)]:mt-1">
      <p role="status" aria-atomic="true" data-overview-counts className="sr-only">{spoken}</p>
      <button type="button" data-broken-count={brokenText === undefined ? "loading" : brokenText === "Unknown" ? "unknown" : "known"} className="min-w-0 rounded-control border border-ink-500/50 bg-surface-raised/60 px-3 py-2 text-left" onClick={() => onSelectView("issues")}><span className="flex items-center justify-between text-2xs text-ink-200 sm:block">Broken<strong className="text-xl tabular-nums text-ink-50 sm:hidden">{count(brokenText)}</strong></span><span className="mt-1 flex flex-wrap items-center gap-1 sm:gap-2"><strong className="hidden text-xl tabular-nums text-ink-50 sm:inline">{count(brokenText)}</strong>{Object.entries(data?.broken?.by_severity ?? {}).filter(([, value]) => value > 0).map(([severity, value]) => <span key={severity} className={`pill ${severity === "critical" ? `pill-bad ${criticalPillText}` : `pill-warn ${warningPillText}`}`}>{overviewCount(value, data?.count_capped)} {severity}</span>)}</span>{data && brokenTotal === 0 && !data.count_capped && <span className="text-xs text-ink-400">{data.sync.state === "stale" || data.sync.partial || data.truncated || data.partial_failures?.length || issuesFailed ? "No broken workloads" : "No broken workloads"}</span>}</button>
      <button type="button" data-change-count={changeText === undefined ? "loading" : changeText === "Unknown" ? "unknown" : "known"} className="min-w-0 rounded-control border border-ink-500/50 bg-surface-raised/60 px-3 py-2 text-left" onClick={() => onOpenChanges ? onOpenChanges() : onSelectView("timeline")}><span className="block text-2xs text-ink-200">Changes in 60 min</span><span className="mt-1 flex items-end justify-between gap-2"><strong className="text-xl tabular-nums text-ink-50">{count(changeText)}</strong>{changeText === undefined
        ? <span aria-hidden="true" className="flex h-7 w-1/2 items-end gap-1">{buckets.map((_, index) => <span key={index} className="sk h-full min-w-0 flex-1 rounded-t-sm" />)}</span>
        : <span role="img" aria-label={activityLabel} className="flex h-7 w-1/2 items-end gap-1">{buckets.map((value, index) => value === null
          ? <span key={index} data-bucket="not-counted" title="Not counted in full" className="h-full min-w-0 flex-1 rounded-t-sm border border-dashed border-ink-300 bg-ink-600/40" />
          : <span key={index} data-bucket={value} className={`min-w-0 flex-1 rounded-t-sm ${value ? "bg-accent" : "bg-ink-600"}`} style={{ height: `${value ? Math.max(12, value / peak * 100) : 8}%` }} />)}</span>}</span>{showBucketCaption && <span data-bucket-caption className={`mt-1 block text-2xs leading-[0.875rem] text-ink-200 ${bucketCaptionSpace}`}>{bucketsCapped ? "Older intervals not counted in full" : null}</span>}</button>
    </div>}
    {/* While the issue answer is on its way the rows area reserves the rows
        it expects (five, the most the Overview asks for, or fewer when an
        earlier answer in this tab counted fewer), each at a typical row's
        height, so the cards below barely move when the rows arrive. Once the
        rows are known the area is as tall as they are: no empty space under
        short rows. */}
    {rowSlots > 0 && <div data-issue-rows={rowSlots} className={`dark-scroll overflow-y-auto overscroll-contain ${data ? issueRowsMax : issueRowsReserve[rowSlots]}`} {...(data ? {} : { role: "status", "aria-label": warmingNow ? "Checking access to stored data" : "Loading break timeline" })}>
      {data ? <div className="divide-y divide-ink-700">{data.items.slice(0, 5).map((issue) => <BreakRow key={issue.root.uid ?? issue.root.name} issue={issue} resource={resourceFor(issue)} onSelectResource={onSelectResource} clusterId={clusterId} sourceSync={issuesFailed ? undefined : data.sync} sourceFailures={data.partial_failures} warningsOwned />)}</div>
        : <div className="space-y-2 p-4">{warmingNow && <p data-checking-access className="text-xs text-ink-300">Checking access to stored data…</p>}{Array.from({ length: rowSlots }, (_, index) => <div key={index} aria-hidden="true" className={`sk ${index === 0 && warmingNow ? "h-14" : "h-20"}`} />)}</div>}
    </div>}
    {data && (data.broken?.total ?? 0) > data.items.length ? <button type="button" className="flex w-full items-center gap-2 border-t border-ink-700 px-4 py-2 text-xs text-link" onClick={() => onSelectView("issues")}>{data.broken!.total - data.items.length} more<ArrowRight size={12} aria-hidden="true" />Issues</button>
      : !data && issuesLoading && reserveMore && <div aria-hidden="true" data-more-reserved className="h-[33px] border-t border-ink-700" />}
    {!data && !issuesLoading && !issues.isError && <p role="status" className="p-4 text-xs text-ink-300">Could not load the breaks.</p>}
    {issuesFailed && <p role="status" className="p-4 text-xs text-ink-300">Could not load the breaks.{data && " Showing the last data."}{/* A by-design limit of this access is not retried. */}{!historyOff && <button type="button" className="ml-2 text-link underline" onClick={() => void issues.refetch()}>Retry</button>}</p>}
    {data && !warningsOwned && <div className="px-2"><KubernetesWarnings warnings={warnings} scope={JSON.stringify([clusterId, blocked])} /></div>}
  </section>;
}
