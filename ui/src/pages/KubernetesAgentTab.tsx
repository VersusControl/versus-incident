import { useId, useLayoutEffect, useRef, useState, type RefObject } from "react";
import { useMutation } from "@tanstack/react-query";
import { Switch } from "@/components/settings/FormControls";
import { ApiError, type KubernetesAgentSettings } from "@/lib/api";
import { applyLearningEdits, emptiesInclude, excludeEdits, hasEdits, includeEdits, learningEditCount, pendingLearningEdits, type LearningEdits } from "@/lib/kubernetesSettingsEdits";
import { useKubernetesCluster, useKubernetesQuery } from "@/lib/useKubernetesCluster";
import { LearningCard, LearningFindings, LearningWarnings, type LaneRowInput } from "./KubernetesAgentLearning";
import { codeText, errorSentence, readableLabel, sentenceFor, serverText } from "@/lib/plainText";
import { useLearningStatus } from "@/lib/useLearningStatus";
import { useStoreAgentSettings } from "@/lib/useStoreAgentSettings";

function namespaceList(text: string): string[] {
  return text.split(/[\s,]+/).map((name) => name.trim()).filter(Boolean);
}

function foundBackend(match: { kind: string; namespace: string }): string {
  return `Found ${readableLabel(match.kind)} in the ${match.namespace} namespace.`;
}

const noTraceBackend = "No tracing backend was found in this cluster. Link one as a trace data source.";

// The lines under the Traces row. A server without the toggle gate gets the
// single preferred match it always sent; a disabled gate or a linked source
// that answered shows the gate's sentence; detected backends show one line per
// kind and namespace.
function traceLines(detected: KubernetesAgentSettings["detected"]): string[] {
  const gate = detected.trace_toggle;
  if (!gate) return [detected.traces ? foundBackend(detected.traces) : noTraceBackend];
  if (gate.state === "disabled" || gate.reason === "linked_source_answers") return [serverText(gate.message, noTraceBackend)];
  const matches = detected.trace_detection?.matches?.length ? detected.trace_detection.matches : detected.traces ? [detected.traces] : [];
  const lines = [...new Set(matches.map(foundBackend))];
  if (!lines.length) return [serverText(gate.message, "Found a tracing backend in this cluster.")];
  return gate.linked_source?.name ? lines : [...lines, `Link ${readableLabel((matches.find((match) => "store" in match && match.store) ?? matches[0]).kind)} as a trace data source to learn from it.`];
}

// The linked trace source's last answer, unless the gate's own line already
// names the source that answered.
function linkedTraceLine(detected: KubernetesAgentSettings["detected"]): string | undefined {
  const gate = detected.trace_toggle;
  const linked = gate?.linked_source;
  if (!linked?.name || gate?.reason === "linked_source_answers") return undefined;
  return linked.answered ? `${linked.name} answers.` : `${linked.name} did not answer. ${sentenceFor("linkedSource", linked.class.replace(/_/g, " "), "Check its address and credentials.")}`;
}

const learningLanes = ["logs", "events", "metrics", "traces"] as const;
type LearningLane = typeof learningLanes[number];
const laneLabels: Record<LearningLane, string> = { logs: "Logs learning", events: "Events learning", metrics: "Metrics learning", traces: "Traces learning" };

/** Why a save was refused because the cluster has no CPU and memory data; undefined for any other failure. */
function metricsRefusal(error: unknown): string | undefined {
  if (!(error instanceof ApiError) || !error.body || typeof error.body !== "object") return undefined;
  return "code" in error.body && error.body.code === "metrics_not_served" ? codeText.request.metrics_not_served : undefined;
}

export function KubernetesAgentTab({ clusterName }: { clusterName?: string }) {
  const { client, cluster } = useKubernetesCluster();
  const settings = useKubernetesQuery({ queryKey: ["kubernetes-agent-settings"], queryFn: () => client.kubernetesAgentSettings(), retry: false, refetchInterval: false });
  // The learning status is read once the settings are on screen; its
  // warnings sit behind the one marker next to the title.
  const status = useLearningStatus(settings.data !== undefined);
  return <section aria-label="Kubernetes Agent" className="min-w-0 p-1 text-xs sm:p-4">
    <header className="mb-4 flex flex-wrap items-center gap-3">
      <h2 className="text-lg font-semibold text-ink-50">Agent</h2>
      <span className="pill">cluster {cluster ?? clusterName ?? "Unavailable"}</span>
      {settings.data && !settings.data.can_write && <span className="pill">Read only</span>}
      {(settings.data || !settings.isError) && <LearningWarnings warnings={status.data?.warnings} general={settings.isError ? ["The settings shown may be out of date. Reload the page to read them again."] : []} />}
    </header>
    {settings.isPending && <p role="status">Loading Agent settings...</p>}
    {settings.isError && !settings.data && <p role="alert" className="text-sev-warning-text">Could not load the Agent settings.<button type="button" className="btn ml-2" onClick={() => void settings.refetch()}>Retry</button></p>}
    {settings.data && <AgentSettings key={cluster ?? "default"} settings={settings.data} />}
  </section>;
}

/** Thrown instead of saving when merged removals would include all namespaces; the user confirms by saving again. */
class IncludesAllNamespaces extends Error {}

/**
 * A namespace list as text. `stored` is the saved list and `names` the same
 * list with the unsaved edits. What the user typed is compared with the list
 * they were shown, so a name another admin changed since is not taken for
 * their edit. The text follows a newer stored list once the input is left.
 */
function NamespaceInput({ label, placeholder, stored, names, disabled, onNames }: { label: string; placeholder?: string; stored: string[]; names: string[]; disabled: boolean; onNames: (shown: string[], typed: string[]) => void }) {
  const [shown, setShown] = useState({ stored, text: names.join(", ") });
  const [focused, setFocused] = useState(false);
  if (!focused && shown.stored.join() !== stored.join()) setShown({ stored, text: names.join(", ") });
  return <label className="flex flex-col gap-1 text-ink-300">{label}<input className="input w-56" placeholder={placeholder} value={shown.text} disabled={disabled} onFocus={() => setFocused(true)} onBlur={() => setFocused(false)}
    onChange={(event) => { setShown({ ...shown, text: event.target.value }); onNames(shown.stored, namespaceList(event.target.value)); }} /></label>;
}

// While the Save bar shows, the settings stretch to the bottom of the page's
// scroll area, so the bar (pushed down with mt-auto) rests on the window
// bottom even when the tab is shorter than the window. Long content is left
// as it is: the bar's sticky bottom-0 already pins it there.
function useFillScrollArea(ref: RefObject<HTMLDivElement | null>, active: boolean) {
  useLayoutEffect(() => {
    const root = ref.current;
    const area = root?.closest("main");
    if (!root || !area || !active) { if (root) root.style.minHeight = ""; return; }
    const fit = () => {
      // The space under the settings inside the scroll area: each enclosing
      // box's bottom padding and border, and their bottom margins.
      let below = parseFloat(getComputedStyle(root).marginBottom) || 0;
      for (let el = root.parentElement; el; el = el.parentElement) {
        const style = getComputedStyle(el);
        below += (parseFloat(style.paddingBottom) || 0) + (parseFloat(style.borderBottomWidth) || 0);
        if (el === area) break;
        below += parseFloat(style.marginBottom) || 0;
      }
      const top = root.getBoundingClientRect().top - area.getBoundingClientRect().top - area.clientTop + area.scrollTop;
      const fill = Math.floor(area.clientHeight - top - below);
      root.style.minHeight = fill > 0 ? `${fill}px` : "";
    };
    fit();
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(fit);
    observer?.observe(area);
    window.addEventListener("resize", fit);
    return () => { observer?.disconnect(); window.removeEventListener("resize", fit); root.style.minHeight = ""; };
  }, [ref, active]);
}

function AgentSettings({ settings }: { settings: KubernetesAgentSettings }) {
  const { client } = useKubernetesCluster();
  const storeSettings = useStoreAgentSettings();
  const [edits, setEdits] = useState<LearningEdits>({});
  const [saved, setSaved] = useState(false);
  // An edit the settings now hold is no longer a change, so it is dropped.
  const pending = settings.can_write ? pendingLearningEdits(settings.learning, edits) : {};
  if (JSON.stringify(pending) !== JSON.stringify(edits)) setEdits(pending);
  const learning = applyLearningEdits(settings.learning, pending);
  const [scopeOpen, setScopeOpen] = useState(false);
  // Status is read again about every 30 s; the read stops when the Agent tab
  // unmounts.
  const status = useLearningStatus();
  const blocked = status.data?.state === "needs_enterprise";
  // Until the status is known the build may not support learning, so a save
  // could store settings that do nothing.
  const learningLocked = !settings.can_write || status.data === undefined || blocked;
  const anyLaneOn = learningLanes.some((name) => settings.learning[name]);
  // A disabled gate locks only the Traces switch. The stored value is shown
  // and saved as it is, never turned off for the caller.
  const tracesGated = settings.detected.trace_toggle?.state === "disabled";
  const tracesKept = tracesGated && settings.learning.traces;
  const tracesStatusId = useId();
  const tracesKeptId = useId();
  // A cluster that does not serve metrics locks the Metrics switch only
  // against turning it on: a saved on value stays usable, so it can be turned
  // off, and so does an unsaved on. An unknown answer never locks it.
  const metricsGate = settings.detected.metrics_toggle?.state === "disabled" ? settings.detected.metrics_toggle : undefined;
  const metricsLocked = metricsGate !== undefined && !settings.learning.metrics && !learning.metrics;
  const metricsStatusId = useId();
  const edit = (next: LearningEdits) => { setSaved(false); setEdits({ ...pending, ...next }); };
  // Log capture is saved in the cluster settings. This save sends learning
  // only, so neither view can write the other's fields. It starts from the
  // settings as they are now, so what another admin changed since this page
  // was loaded is kept; without that read nothing is saved. A save that fails
  // after it shows those settings, with the edits still unsaved.
  const save = useMutation({
    mutationFn: async () => {
      const fresh = await client.kubernetesAgentSettings();
      const changed = pendingLearningEdits(fresh.learning, pending);
      if (!hasEdits(changed)) return fresh;
      try {
        if (emptiesInclude(fresh.learning, changed)) throw new IncludesAllNamespaces();
        return await client.kubernetesSaveAgentSettings({ learning: applyLearningEdits(fresh.learning, changed) });
      } catch (error) {
        await storeSettings(fresh);
        throw error;
      }
    },
    onError: (error) => { if (error instanceof IncludesAllNamespaces) setEdits((current) => ({ ...current, include: { mode: "all", added: [], removed: [] } })); },
    onSuccess: async (result) => { await storeSettings(result); setEdits({}); setScopeOpen(false); setSaved(true); },
  });
  const discard = () => { setEdits({}); setSaved(false); setScopeOpen(false); save.reset(); };
  const changes = learningEditCount(pending);
  const root = useRef<HTMLDivElement>(null);
  useFillScrollArea(root, changes > 0);
  const lane = (field: LearningLane): Pick<LaneRowInput, "on" | "control" | "unsaved" | "why"> => {
    const unsaved = pending[field] !== undefined;
    const gated = field === "traces" ? tracesGated : field === "metrics" && metricsLocked;
    const describedBy = !gated ? undefined : field === "metrics" ? metricsStatusId : tracesKept ? `${tracesStatusId} ${tracesKeptId}` : tracesStatusId;
    return {
      on: learning[field],
      unsaved,
      why: unsaved ? (learning[field] ? "Starts learning when you save" : "Stops learning when you save") : undefined,
      control: <Switch label={laneLabels[field]} checked={learning[field]} disabled={learningLocked || save.isPending || gated}
        describedBy={describedBy}
        onChange={(checked) => { if (!learningLocked && !gated) edit({ [field]: checked }); }} />,
    };
  };
  const unsavedTag = <span className="pill pill-warn">Unsaved</span>;
  const logs = lane("logs"), events = lane("events"), metrics = lane("metrics"), traces = lane("traces");
  const scope = learning.scope;
  const logsOffUnsaved = logs.unsaved && !learning.logs;
  const linkedTrace = linkedTraceLine(settings.detected);
  const refusal = metricsRefusal(save.error);
  const tracesFound = <div id={tracesStatusId}>{traceLines(settings.detected).map((line) => <p key={line} className="break-words">{line}</p>)}</div>;
  const metricsFound = metricsGate && <p id={metricsStatusId} className="break-words">{serverText(metricsGate.message, codeText.request.metrics_not_served)}</p>;
  const rows: LaneRowInput[] = [
    {
      lane: "logs", ...logs,
      nameExtra: <>{logs.unsaved && unsavedTag}{!logsOffUnsaved && <button type="button" className="whitespace-nowrap text-link hover:underline disabled:cursor-not-allowed disabled:text-ink-400 disabled:no-underline" disabled={learningLocked} aria-expanded={scopeOpen} onClick={() => setScopeOpen((open) => !open)}>Edit scope</button>}</>,
      after: scopeOpen && !learningLocked && !logsOffUnsaved && <div className="flex flex-wrap gap-3">
        <NamespaceInput label="Include namespaces" placeholder="All namespaces" stored={settings.learning.scope.include} names={scope.include} disabled={save.isPending} onNames={(shown, typed) => edit({ include: includeEdits(shown, typed) })} />
        <NamespaceInput label="Exclude namespaces" stored={settings.learning.scope.exclude} names={scope.exclude} disabled={save.isPending} onNames={(shown, typed) => edit({ exclude: excludeEdits(shown, typed) })} />
      </div>,
    },
    { lane: "events", ...events, nameExtra: events.unsaved && unsavedTag },
    {
      lane: "metrics", ...metrics, nameExtra: metrics.unsaved && unsavedTag,
      // As for Traces: a locked switch always shows the gate's line.
      why: metrics.why ?? (metricsLocked ? metricsFound : undefined),
      found: metricsFound,
    },
    {
      lane: "traces", ...traces, nameExtra: traces.unsaved && unsavedTag,
      // A locked switch is described by the gate's line, so that line always shows.
      why: traces.why ?? (tracesGated ? tracesFound : undefined),
      found: tracesFound,
      below: (linkedTrace || tracesKept) && <>{linkedTrace && <p>{linkedTrace}</p>}{tracesKept && <p id={tracesKeptId}>Traces is on. Learning starts when a trace data source answers.</p>}</>,
    },
  ];
  return <div ref={root} data-agent-settings className="flex flex-col gap-5">
    <LearningCard status={status} anyLaneOn={anyLaneOn} rows={rows} />
    <LearningFindings status={status} />
    {saved && <p role="status" className="sr-only">Agent settings saved.</p>}
    {/* mt-auto takes the free height of a short tab, so the bar starts at the bottom of the scroll area. The negative bottom margin reaches over the padding below the bar (this section's and the explorer column's), so at the end of the page the bar still rests on the window bottom. */}
    {changes > 0 && <div role="region" aria-label="Unsaved changes" className="sticky bottom-0 z-sticky -mx-1 -mb-4 mt-auto flex flex-wrap items-center gap-3 border-t border-ink-600 bg-surface-raised px-4 py-3 shadow-overlay sm:-mx-4 sm:-mb-10">
      <span className="inline-flex items-center gap-2 text-ink-100"><i aria-hidden="true" className="size-2 rounded-full bg-sev-warn" />{changes} unsaved {changes === 1 ? "change" : "changes"}</span>
      {save.isError && <span role="alert" className="flex min-w-0 flex-wrap gap-x-3 text-sev-critical-text">{refusal ?? (save.error instanceof IncludesAllNamespaces ? "This includes all namespaces. Save again to confirm." : `Changes not saved. ${errorSentence(save.error)}`)}</span>}
      <span className="ml-auto flex gap-2">
        <button type="button" className="btn" disabled={save.isPending} onClick={discard}>Discard</button>
        <button type="button" className="btn btn-primary" disabled={save.isPending} onClick={() => save.mutate()}>{save.isPending ? "Saving..." : "Save changes"}</button>
      </span>
    </div>}
  </div>;
}
