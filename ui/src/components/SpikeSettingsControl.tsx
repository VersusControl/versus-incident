import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { TrendingUp } from "lucide-react";
import { api, type SpikeSettings } from "@/lib/api";
import { InfoHint } from "@/components/InfoHint";
import {
  SaveButton,
  SettingsCard,
  SettingsError,
  SettingsFooter,
  SettingsSkeleton,
} from "@/components/settings/SettingsCard";
import { FormRow, SETTINGS_INPUT } from "@/components/settings/FormControls";
import { ReadOnlyPill, ValueList, ValueRow } from "@/components/settings/ReadOnlyValues";
import { usePermission } from "@/lib/usePermission";
import { useSettingsForm } from "@/lib/useSettingsForm";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";
import { usualRateOf, usualRates } from "@/lib/usualRates";

// SPIKE_DOCS is the docsify docs page the info icon points to (hash routing).
const SPIKE_DOCS = "https://docs.versusincident.com/#/agent/spike";

const CARD = {
  icon: <TrendingUp size={15} />,
  title: "Spikes",
  description: "Applies to every log pattern",
};

// SpikeSettingsControl — the runtime settings panel for the spike detector's
// GLOBAL default baseline mode. It reads/writes the non-secret setting via
// GET/PUT /api/admin/agent/spike-settings (gateway secret, like the rest of the
// admin surface). This is the global default; a pattern's own baseline-mode
// override still wins over it.
export function SpikeSettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const canChange = usePermission("runtime:manage");

  const settings = useQuery({
    queryKey: ["spike-settings"],
    queryFn: api.getSpikeSettings,
    staleTime: 30_000,
  });

  const { form, setForm, dirty, reset } = useSettingsForm<SpikeSettings>(settings.data);

  const save = useMutation({
    mutationFn: (s: SpikeSettings) => api.updateSpikeSettings(s),
    onSuccess: (saved) => {
      reset(saved);
      qc.setQueryData(["spike-settings"], saved);
      toast.push({ tone: "ok", title: "Spike settings saved" });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Couldn't save spike settings",
        description: errorSentence(err),
      });
    },
  });

  // Error first: on a failed load `form` is still null, so a `!form` check
  // ahead of this one would spin on "Loading…" forever.
  if (settings.isError) {
    return (
      <SettingsCard {...CARD}>
        <SettingsError
          error={settings.error}
          onRetry={() => settings.refetch()}
          retrying={settings.isRefetching}
          context="Couldn't load spike settings"
        />
      </SettingsCard>
    );
  }
  if (settings.isLoading || !form) {
    return <SettingsSkeleton label="Loading spike settings" rows={1} />;
  }

  if (!canChange) {
    const mode = (settings.data ?? form).baseline_mode;
    return (
      <SettingsCard {...CARD} meta={<ReadOnlyPill />}>
        <ValueList>
          <ValueRow k="Compare log volume with">
            {usualRates.find((rate) => rate.id === usualRateOf(mode))?.label}
          </ValueRow>
        </ValueList>
      </SettingsCard>
    );
  }

  const active = usualRates.find((rate) => rate.id === usualRateOf(form.baseline_mode));

  return (
    <SettingsCard
      {...CARD}
      footer={
        <SettingsFooter dirty={dirty}>
          <SaveButton saving={save.isPending} onClick={() => save.mutate(form)} />
        </SettingsFooter>
      }
    >
      <FormRow
        label="Compare log volume with"
        htmlFor="spike-baseline-mode"
        info={
          <InfoHint
            label="About finding spikes"
            text="What the agent compares log volume with to find a spike."
            href={SPIKE_DOCS}
            linkLabel="Read the spike detection docs"
          />
        }
      >
        <select
          id="spike-baseline-mode"
          className={`${SETTINGS_INPUT} max-w-xs`}
          value={form.baseline_mode}
          onChange={(e) => setForm((f) => (f ? { ...f, baseline_mode: e.target.value } : f))}
        >
          {usualRates.map((rate) => (
            <option key={rate.id} value={rate.id}>
              {rate.label}
            </option>
          ))}
        </select>
        {active && <p className="mt-1.5 text-2xs text-ink-400">{active.meaning}</p>}
      </FormRow>
    </SettingsCard>
  );
}
