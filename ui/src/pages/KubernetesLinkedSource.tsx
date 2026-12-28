import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ArrowRight, Check, ChevronDown, ExternalLink, FileText, FlaskConical, Link2, Lock, Save, Settings } from "lucide-react";
import { IconChip } from "@/components/IconChip";
import { Link } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { errorSentence, serverError } from "@/lib/plainText";
import { ApiError, type KubernetesAgentSettings, type KubernetesLogFields, type KubernetesLogSourceType } from "@/lib/api";
import { useKubernetesCluster } from "@/lib/useKubernetesCluster";
import { InfoTip } from "./KubernetesAgentLearning";
import { dateTimeLabel } from "@/lib/kubernetesClock";

const sourceTypes: Array<{ type: KubernetesLogSourceType; name: string; tile: string; hint: string; scope: string; noun: string; defaults: KubernetesLogFields }> = [
  { type: "loki", name: "Loki", tile: "Lk", hint: "labels", scope: "Reads log lines that match", noun: "label", defaults: { namespace: "namespace", pod: "pod", container: "container" } },
  { type: "elasticsearch", name: "Elasticsearch", tile: "Es", hint: "fields", scope: "Reads the index", noun: "field", defaults: { namespace: "kubernetes.namespace_name", pod: "kubernetes.pod_name", container: "kubernetes.container_name", time: "@timestamp", message: "message" } },
  { type: "cloudwatchlogs", name: "CloudWatch Logs", tile: "Cw", hint: "log group", scope: "Reads the log group", noun: "field", defaults: { namespace: "kubernetes.namespace_name", pod: "kubernetes.pod_name", container: "kubernetes.container_name", message: "log" } },
  { type: "graylog", name: "Graylog", tile: "Gl", hint: "stream", scope: "Reads the stream", noun: "field", defaults: { namespace: "kubernetes_namespace_name", pod: "kubernetes_pod_name", container: "kubernetes_container_name" } },
  { type: "splunk", name: "Splunk", tile: "Sp", hint: "index and sourcetype", scope: "Reads the index and source type", noun: "field", defaults: { namespace: "namespace", pod: "pod", container: "container_name" } },
  { type: "signoz", name: "SigNoz", tile: "Sz", hint: "resource attributes", scope: "Reads logs that match", noun: "attribute", defaults: { namespace: "k8s.namespace.name", pod: "k8s.pod.name", container: "k8s.container.name" } },
];

function Health({ source, className = "text-2xs" }: { source: KubernetesAgentSettings["sources"][number]; className?: string }) {
  const label = { healthy: "healthy", slow: "slow", failing: "failing", not_checked: "not checked yet" }[source.health] ?? "not checked yet";
  return <span className={`inline-flex items-center gap-1.5 text-ink-300 ${className}`} title={source.checked_at ? `Last checked ${dateTimeLabel(source.checked_at)}` : "Not checked yet"}><i aria-hidden="true" className={`size-1.5 shrink-0 rounded-full ${source.health === "healthy" ? "bg-sev-ok" : source.health === "slow" ? "bg-sev-warn" : source.health === "failing" ? "bg-sev-critical" : "bg-ink-400"}`} />{label}</span>;
}

/** An hour and minute in UTC, as "17:14"; undefined for anything that is not a time. */
function utcClock(value: string): string | undefined {
  const at = new Date(value);
  return Number.isFinite(at.getTime()) ? at.toISOString().slice(11, 16) : undefined;
}

/** The test read's window, as "17:14 to 17:29 UTC". */
function utcRange(from?: string, to?: string): string | undefined {
  const start = from && utcClock(from), end = to && utcClock(to);
  return start && end ? `${start} to ${end} UTC` : undefined;
}

const linkTestCodes: Record<string, string> = {
  unauthorized: "The log source refused the read. Check the permissions of its credentials.",
  not_found: "The log source or the workload was not found. Check the source and the cluster.",
  timeout: "The log source took too long to answer. Try again.",
  invalid_mapping: "The field names are not valid. Check them, then test again.",
};

/** Why a link test failed: the server's sentence for it, or ours for a server that sends only the code. */
function testError(error: Error) {
  const general = "The link could not be tested. Try again.";
  if (!(error instanceof ApiError)) return general;
  const body = error.body && typeof error.body === "object" ? error.body as { error?: unknown; code?: unknown; message?: unknown } : {};
  const code = [body.code, body.error].find((value) => typeof value === "string");
  if (typeof code === "string" && Object.hasOwn(linkTestCodes, code)) return serverError(body.message, linkTestCodes[code]);
  // Any other answer is not about the source: the sign-in, the role or Versus itself.
  return errorSentence(error, general);
}

/** One read of the linked source, as the link test reports it. */
interface LinkedQuery { from?: string; to?: string; query?: unknown }

/** The query as the source's own tools take it: a query string as it is, a CloudWatch filter pattern, or the search body. */
function queryText({ query }: LinkedQuery): string {
  if (typeof query === "string") return query;
  if (!query || typeof query !== "object") return "";
  if ("filter_pattern" in query && typeof query.filter_pattern === "string") return query.filter_pattern;
  return JSON.stringify(query, null, 2);
}

const pickerColumns = ["", "", "sm:grid-cols-2", "sm:grid-cols-3"];

/**
 * The Log capture card. `delay` is the ingestion delay field, shown under the
 * mapping fields; `saveBlocked` keeps Save off while a field is invalid and
 * `saveStatus` is shown beside Save. Unlinking a source, or a linked source
 * that is gone, has no mapping, so the card then shows its own Save row.
 */
export function KubernetesLinkedSource({ settings, fields, selected, savedSource, onSelect, onFields, onSave, saving, saveBlocked = false, saveStatus, delay }: {
  settings: KubernetesAgentSettings; fields: KubernetesAgentSettings["break_logs"]["fields"]; selected: string; savedSource: string;
  onSelect: (name: string) => void; onFields: (type: KubernetesLogSourceType, fields: KubernetesLogFields) => void; onSave: () => void; saving: boolean;
  saveBlocked?: boolean; saveStatus?: ReactNode; delay?: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const [openUp, setOpenUp] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const pickerID = useId();
  const source = (settings.sources ?? []).find((item) => item.name === selected);
  const config = sourceTypes.find((item) => item.type === source?.type);
  const readState = source && selected === savedSource ? "Linked" : source ? "Not saved" : "Not linked";
  // One picker column per source type that has sources, so names get the
  // width an empty column would leave unused.
  const presentTypes = sourceTypes.filter((type) => (settings.sources ?? []).some((item) => item.type === type.type)).length;
  return <section aria-label="Log capture at break" className="card min-w-0 text-xs">
    <header className="card-header gap-3"><div className="flex min-w-0 items-center gap-3"><IconChip icon={<FileText size={16} />} /><h3 className="card-title">Log capture at break</h3><InfoTip label="About log capture">When a workload breaks, Versus captures the logs around it. Kubernetes container logs are always read first.</InfoTip></div></header>
    <div className="px-4">
    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-ink-500/40 py-3"><div className="flex items-center gap-1"><h4 className="font-medium text-ink-100">Kubernetes container logs</h4><InfoTip label="About Kubernetes container logs">Current and previous logs, kept for up to 24 hours. Captured history may be incomplete.</InfoTip></div><span className="pill pill-good">Always on</span></div>
    <div className="relative py-3" onKeyDown={(event) => { if (event.key === "Escape" && open) { setOpen(false); trigger.current?.focus(); } }} onBlur={(event) => { if (!event.currentTarget.contains(event.relatedTarget)) setOpen(false); }}>
      <div className="flex flex-wrap items-center justify-between gap-3"><div className="flex items-center gap-1"><h4 className="font-medium text-ink-100">Linked log data source</h4><InfoTip label="About the linked log data source">Optional, one per cluster. Fills gaps, including logs of pods that no longer exist.</InfoTip></div>
        {settings.can_write ? <button ref={trigger} type="button" className="btn min-w-48 max-w-full justify-between" disabled={!settings.sources?.length || saving} aria-expanded={open} aria-controls={pickerID} onClick={() => { setOpenUp(window.innerHeight - (trigger.current?.getBoundingClientRect().bottom ?? 0) < 330); setOpen(!open); }}>{selected || (settings.sources?.length ? "None" : "None available")}<ChevronDown size={14} aria-hidden="true" /></button> : <span className="pill max-w-full break-all whitespace-normal">{selected || "None"}</span>}
      </div>
      {open && <div id={pickerID} aria-label="Configured log sources" className={`fixed inset-x-3 bottom-16 top-16 z-20 overflow-y-auto rounded-control border border-ink-500 bg-surface-raised p-3 shadow-overlay sm:absolute sm:inset-x-0 sm:max-h-[min(28rem,70vh)] ${openUp ? "sm:bottom-full sm:top-auto" : "sm:top-full sm:bottom-auto"} lg:left-auto lg:w-[min(50rem,100%)]`}>
        <button type="button" className="flex min-h-9 w-full flex-wrap items-center gap-2 text-left text-ink-100" onClick={() => { onSelect(""); setOpen(false); trigger.current?.focus(); }}>None <span className="text-ink-300">Kubernetes container logs only</span>{!selected && <Check size={14} />}</button>
        <div className={`grid gap-4 border-y border-ink-600 py-3 ${pickerColumns[Math.min(presentTypes, 3)]}`}>{sourceTypes.map((type) => {
          const sources = (settings.sources ?? []).filter((item) => item.type === type.type);
          return sources.length ? <section aria-label={`${type.name} sources`} key={type.type}><h5 className="mb-2 flex items-center gap-2 font-medium text-ink-200"><span className="rounded-control border border-ink-500 px-1 text-2xs">{type.tile}</span>{type.name}</h5>{sources.map((item) => <button type="button" key={item.name} className={`mb-1 block min-h-12 w-full rounded-control p-2 text-left ${selected === item.name ? "bg-accent-subtle" : "hover:bg-ink-700"}`} onClick={() => { onSelect(item.name); setOpen(false); trigger.current?.focus(); }}>{/* The name line: the whole name, wrapped where it is too long so names that share a prefix stay apart, then its health; the line below names the field kind. */}<span className="flex min-w-0 items-center gap-2"><span className="min-w-0 text-ink-100 break-words" title={item.name} data-source-name>{item.name}</span><Health source={item} className="shrink-0 text-xs" />{selected === item.name && <Check size={12} className="ml-auto shrink-0" />}</span><span className="mt-1 block min-w-0 text-ink-300">{type.hint}</span></button>)}</section> : null;
        })}</div>
        <Link to="/settings?tab=agent-sources" className="mt-3 flex min-h-8 items-center gap-2 text-link"><Settings size={13} />Add a log data source in Settings, Data sources</Link>
      </div>}
    </div>
    {!settings.sources?.length && <div className="flex flex-wrap items-center justify-between gap-3 rounded-control border border-dashed border-ink-500 px-4 py-3"><div className="flex items-center gap-1"><h4 className="font-medium text-ink-100">Add a log data source</h4><InfoTip label="Supported log data sources">Loki, Elasticsearch, CloudWatch Logs, Graylog, Splunk and SigNoz are supported. Kubernetes container logs are still captured at every break.</InfoTip></div><div className="flex flex-wrap gap-4"><a href="https://docs.versusincident.com/#/agent/data-sources" target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-link">Read the data sources guide<ExternalLink size={12} /></a><Link className="text-link" to="/settings?tab=agent-sources">Data sources settings</Link></div></div>}
    <div className="py-3"><h4 className="flex items-center gap-1 text-2xs uppercase tracking-wider text-ink-300">Where Versus reads logs<InfoTip label="About where Versus reads logs">Versus reads the container logs first, then the linked source for the logs that are missing. A cluster can have one linked source.</InfoTip></h4>
      <ol aria-label="Where Versus reads logs" className="mt-2 flex flex-wrap items-center gap-2">
        <li className="flex items-center gap-2 rounded-control border border-ink-500 bg-surface-raised px-3 py-1.5 text-ink-100"><span aria-hidden="true" className="inline-flex size-4 items-center justify-center rounded-full border border-ink-400 text-2xs">1</span>Kubernetes container logs<span className="sr-only">Always</span></li>
        <li aria-hidden="true" className="text-ink-300"><ArrowRight size={16} /></li>
        <li className={`flex items-center gap-2 rounded-control border px-3 py-1.5 ${source ? "border-ink-500 bg-surface-raised text-ink-100" : "border-dashed border-ink-500 text-ink-300"}`}><span aria-hidden="true" className="inline-flex size-4 items-center justify-center rounded-full border border-ink-400 text-2xs">2</span><span className="break-all">{source?.name ?? "Linked source"}</span><span className="text-ink-300">{readState}</span></li>
      </ol>
    </div>
    {source && config && <Mapping key={source.name} source={source} config={config} fields={fields[source.type]} canWrite={settings.can_write} linked={savedSource === source.name} onFields={(value) => onFields(source.type, value)} onSave={onSave} saving={saving} saveBlocked={saveBlocked} saveStatus={saveStatus} delay={delay} />}
    {!source && settings.can_write && (selected !== savedSource || saveStatus) && <div className="flex flex-wrap items-center gap-3 border-t border-ink-600 pb-7 pt-4" aria-live="polite">{saveStatus}<button type="button" className="btn btn-primary ml-auto" disabled={saving || saveBlocked} onClick={onSave}><Save size={14} />{saving ? "Saving..." : "Save"}</button></div>}
    </div>
  </section>;
}

function Mapping({ source, config, fields, canWrite, linked, onFields, onSave, saving, saveBlocked, saveStatus, delay }: {
  source: KubernetesAgentSettings["sources"][number]; config: typeof sourceTypes[number]; fields: KubernetesLogFields; canWrite: boolean; linked: boolean; onFields: (fields: KubernetesLogFields) => void; onSave: () => void; saving: boolean;
  saveBlocked: boolean; saveStatus?: ReactNode; delay?: ReactNode;
}) {
  const { client, key } = useKubernetesCluster();
  const queryClient = useQueryClient();
  const test = useMutation({ mutationFn: () => client.kubernetesTestLink(source.name, fields), onSettled: () => queryClient.invalidateQueries({ queryKey: key("kubernetes-agent-settings") }) });
  const fieldSignature = JSON.stringify(fields);
  const { reset } = test;
  useEffect(() => { reset(); }, [fieldSignature, reset]);
  const valid = Object.values(fields).every((value) => !value || /^[A-Za-z_@][A-Za-z0-9_.\-/@]{0,127}$/.test(value)) && new Set([fields.namespace, fields.pod, fields.container]).size === 3;
  let plans: LinkedQuery[] = [];
  try { const parsed: unknown = JSON.parse(test.data?.preview ?? "[]"); if (Array.isArray(parsed)) plans = parsed; } catch { plans = []; }
  const queries = plans.map(queryText).filter(Boolean);
  const range = utcRange(plans[0]?.from, plans[0]?.to);
  // At least 25px between Test link and Save and the card's bottom border.
  return <section aria-label={`${config.name} mapping`} className="min-w-0 border-t border-ink-600 pb-7 pt-4">
    <header className="mb-3 flex flex-wrap items-center gap-2"><span className="rounded-control border border-ink-500 px-1.5 py-0.5 text-2xs">{config.tile}</span><h4 className="text-sm font-semibold text-ink-100">{config.name} mapping</h4><span className="pill break-all whitespace-normal">{source.name}</span><Health source={source} />{linked && <span className="pill pill-good ml-auto">Linked</span>}</header>
    <p className="mb-4 flex flex-wrap items-center gap-2 bg-surface px-3 py-2 text-ink-300"><Lock size={12} aria-hidden="true" />{source.scope && <>{config.scope} <span className="min-w-0 break-all font-mono text-ink-100">{source.scope}</span></>}<span className={source.scope ? "ml-auto" : undefined}>Set in the data source</span></p>
    <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">{(Object.keys(config.defaults) as Array<keyof KubernetesLogFields>).map((field) => <label className="min-w-0 text-ink-300" key={field}>{field[0].toUpperCase() + field.slice(1)} {config.noun}{canWrite ? <><input className="input mt-1 w-full font-mono" aria-label={`${field[0].toUpperCase() + field.slice(1)} ${config.noun}`} value={fields[field] ?? ""} disabled={saving} maxLength={128} placeholder={config.defaults[field]} onChange={(event) => onFields({ ...fields, [field]: event.target.value })} />{fields[field] && fields[field] !== config.defaults[field] && <span className="mt-1 block break-all text-2xs">default: {config.defaults[field]}</span>}</> : <span className="mt-1 block break-all font-mono text-ink-100">{fields[field] || config.defaults[field]}</span>}</label>)}</div>
    {delay && <div className="mt-4">{delay}</div>}
    {!valid && <p role="alert" className="mt-2 text-sev-warning">Use distinct namespace, pod and container names with letters, digits, underscores, dots, slashes, hyphens or @.</p>}
    <div className="my-4"><div className="mb-2 flex flex-wrap justify-between gap-2"><h5 className="font-medium text-ink-100">Query sent to {config.name}</h5>{range && <span className="pill font-mono">{range}</span>}</div>{queries.length ? <><p className="mb-2 text-ink-300">Versus used this to find the logs of one workload. To check a result, run it in {config.name}.</p><pre aria-label="Query" tabIndex={0} className="max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-control bg-ink-800 p-3 text-2xs text-ink-200">{queries.join("\n\n")}</pre></> : <p className="text-ink-300">Test the link to see the query.</p>}{config.type === "cloudwatchlogs" && <p className="mt-2 text-ink-300">Versus searches the log group set in the data source and matches the field names above.</p>}</div>
    <div className="flex flex-wrap items-center gap-3" aria-live="polite">
      {canWrite && <button type="button" className="btn" disabled={test.isPending || saving || !valid} onClick={() => test.mutate()}><FlaskConical size={14} />{test.isPending ? "Testing..." : test.isError ? "Retry" : "Test link"}</button>}
      {/* A read cut at its limit shows its count with "+". */}
      {test.data && <><span className={`pill max-w-full whitespace-normal ${test.data.lines ? "pill-good" : "pill-accent"}`}>{test.data.lines ? `Found ${test.data.lines.toLocaleString()}${test.data.truncated ? "+" : ""} lines` : "Found 0 lines. Check the field names."}</span><span className="min-w-0 break-all text-ink-300">{test.data.namespace}/{test.data.workload} in the last 15 minutes</span></>}
      {test.isError && <p role="alert" className="min-w-0 text-sev-critical">{testError(test.error)}</p>}
      {saveStatus}
      {canWrite && <button type="button" className="btn btn-primary ml-auto" disabled={saving || saveBlocked || test.isPending || !valid} onClick={onSave}>{linked ? <Save size={14} /> : <Link2 size={14} />}{saving ? "Saving..." : linked ? "Save" : "Use this source"}</button>}
    </div>
  </section>;
}