import { errorSentence } from "@/lib/plainText";
import { useId, useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { CoverageMarker } from "@/components/CoverageMarker";
import type { KubernetesAgentSettings } from "@/lib/api";
import { applyBreakLogsEdits, hasEdits, pendingBreakLogsEdits, type BreakLogsEdits } from "@/lib/kubernetesSettingsEdits";
import { useKubernetesCluster, useKubernetesQuery } from "@/lib/useKubernetesCluster";
import { useStoreAgentSettings } from "@/lib/useStoreAgentSettings";
import { InfoTip } from "./KubernetesAgentLearning";
import { KubernetesLinkedSource } from "./KubernetesLinkedSource";

/**
 * The cluster's settings, opened from the gear at the end of the Kubernetes
 * tab bar. Log capture is saved per cluster, so it lives here rather than on
 * the deployment-wide Settings page.
 */
export function KubernetesClusterSettings({ clusterName }: { clusterName?: string }) {
  const { client, cluster } = useKubernetesCluster();
  const settings = useKubernetesQuery({ queryKey: ["kubernetes-agent-settings"], queryFn: () => client.kubernetesAgentSettings(), retry: false, refetchInterval: false });
  const warnings = [
    ...(settings.data?.linked_source_missing ? [`The saved source ${settings.data.break_logs.linked_source} is no longer available. It is not being read.`] : []),
    ...(settings.data && settings.isError ? ["Settings could not be refreshed"] : []),
  ];
  return <section aria-label="Cluster settings" className="min-w-0 p-1 text-xs sm:p-4">
    <header className="mb-4 flex flex-wrap items-center gap-3">
      <h2 className="text-lg font-semibold text-ink-50">Settings</h2>
      <span className="pill">cluster {cluster ?? clusterName ?? "Unavailable"}</span>
      {settings.data && !settings.data.can_write && <span className="pill">Read only</span>}
      {(settings.data || !settings.isError) && <CoverageMarker reasons={warnings} label={<>Warnings{" "}<span className="tabular-nums">{warnings.length}</span></>} heading={null} regionLabel="Settings warning details" listLabel="Settings warnings" />}
    </header>
    {settings.isPending && <p role="status">Loading settings...</p>}
    {settings.isError && !settings.data && <p role="alert" className="text-sev-warning-text">Could not load the settings.<button type="button" className="btn ml-2" onClick={() => void settings.refetch()}>Retry</button></p>}
    {settings.data && <LogCapture key={cluster ?? "default"} settings={settings.data} />}
  </section>;
}

function LogCapture({ settings }: { settings: KubernetesAgentSettings }) {
  const { client } = useKubernetesCluster();
  const storeSettings = useStoreAgentSettings();
  const [edits, setEdits] = useState<BreakLogsEdits>({});
  const [delayDraft, setDelayDraft] = useState<string>();
  const [delayInvalid, setDelayInvalid] = useState(false);
  const [saved, setSaved] = useState(false);
  const delayID = useId();
  // An edit the settings now hold is no longer a change, so it is dropped.
  const pending = settings.can_write ? pendingBreakLogsEdits(settings.break_logs, edits) : {};
  if (JSON.stringify(pending) !== JSON.stringify(edits)) setEdits(pending);
  const value = applyBreakLogsEdits(settings.break_logs, pending);
  const edit = (next: BreakLogsEdits) => { setSaved(false); setEdits({ ...pending, ...next }); };
  // The save sends log capture only, so it never changes the learning
  // switches. It starts from the settings as they are now, so what another
  // admin changed since this page was loaded is kept; without that read
  // nothing is saved. A save that fails after it shows those settings, with
  // the edits still unsaved.
  const save = useMutation({
    mutationFn: async () => {
      const fresh = await client.kubernetesAgentSettings();
      const changed = pendingBreakLogsEdits(fresh.break_logs, pending);
      if (!hasEdits(changed)) return fresh;
      try {
        return await client.kubernetesSaveAgentSettings({ break_logs: applyBreakLogsEdits(fresh.break_logs, changed) });
      } catch (error) {
        await storeSettings(fresh);
        throw error;
      }
    },
    onSuccess: async (result) => { await storeSettings(result); setEdits({}); setDelayDraft(undefined); setDelayInvalid(false); setSaved(true); },
  });
  const delay = settings.can_write
    ? <>
      <div className="flex items-center gap-1 text-ink-300"><label htmlFor={delayID}>Wait for logs (seconds)</label><InfoTip label="About waiting for logs">How long the log source needs before new logs can be searched. Leave empty to use the usual time for this source.</InfoTip></div>
      <input id={delayID} type="number" min={0} max={3600} step={1} value={delayDraft ?? value.ingest_delay ?? ""} placeholder="Usual time for this source" disabled={save.isPending} aria-invalid={delayInvalid} className="input mt-1 w-56" onChange={(event) => {
        const raw = event.target.value, number = Number(raw);
        setDelayDraft(raw);
        const invalid = event.target.validity.badInput || raw !== "" && (!Number.isInteger(number) || number < 0 || number > 3600);
        setDelayInvalid(invalid);
        setSaved(false);
        if (invalid) return;
        edit({ ingest_delay: raw === "" ? null : number });
      }} />
      {delayInvalid && <p role="alert" className="mt-1 text-sev-warning-text">Enter a whole number from 0 to 3600, or leave empty.</p>}
    </>
    : <div className="text-ink-300">Wait for logs (seconds)<span className="mt-1 block font-mono text-ink-100">{value.ingest_delay === undefined ? "Usual time for this source" : value.ingest_delay}</span></div>;
  const status = save.isError ? <span role="alert" className="text-sev-critical-text">Changes not saved. {errorSentence(save.error)}</span> : undefined;
  // The saved note lives outside the card: unlinking a source removes the
  // card's Save row, and the note must still be read out.
  return <>
    <p role="status" className="sr-only">{saved ? "Log capture saved." : ""}</p>
    <KubernetesLinkedSource settings={settings} fields={value.fields} selected={value.linked_source} savedSource={settings.break_logs.linked_source}
    onSelect={(name) => {
      // The delay field sits in the mapping, which another pick may hide, so
      // an unsaved entry there is dropped rather than block Save unseen.
      setDelayDraft(undefined);
      setDelayInvalid(false);
      edit({ linked_source: name });
    }}
    onFields={(type, fields) => edit({ fields: { ...pending.fields, [type]: fields } })}
    onSave={() => { if (!delayInvalid) save.mutate(); }} saving={save.isPending} saveBlocked={delayInvalid} saveStatus={status} delay={delay} />
  </>;
}
