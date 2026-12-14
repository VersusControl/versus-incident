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
import { useSettingsForm } from "@/lib/useSettingsForm";
import { useToast } from "@/components/toastContext";

// SPIKE_DOCS is the docsify docs page the info icon points to (hash routing).
const SPIKE_DOCS = "https://docs.versusincident.com/#/agent/spike";

// SPIKE_BASELINE_MODES are the three baseline modes the detector can score a
// volume spike against, with a one-line description of each. The GLOBAL default
// picked here applies to every learned pattern that does not carry its own
// per-pattern override.
const SPIKE_BASELINE_MODES: {
  value: string;
  label: string;
  description: string;
}[] = [
  {
    value: "default",
    label: "Default (global baseline)",
    description: "Global EWMA rate baseline: the smoothed normal rate",
  },
  {
    value: "average",
    label: "Average (cumulative mean)",
    description: "Cumulative mean of the rate as the center; never decays",
  },
  {
    value: "time_of_day",
    label: "Time of day (hour-of-day)",
    description: "Per-hour baseline",
  },
];

const CARD = {
  icon: <TrendingUp size={15} />,
  title: "Baseline",
  description: "Global default, a pattern's own override wins over it",
};

// SpikeSettingsControl — the runtime settings panel for the spike detector's
// GLOBAL default baseline mode. It reads/writes the non-secret setting via
// GET/PUT /api/admin/agent/spike-settings (gateway secret, like the rest of the
// admin surface). This is the global default; a pattern's own baseline-mode
// override still wins over it.
export function SpikeSettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();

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
        description: err instanceof Error ? err.message : String(err),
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
    return <SettingsSkeleton label="Loading spike baseline" rows={1} />;
  }

  const active = SPIKE_BASELINE_MODES.find((m) => m.value === form.baseline_mode);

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
        label="Default baseline mode"
        htmlFor="spike-baseline-mode"
        help="Default for every learned pattern"
        info={
          <InfoHint
            label="About the spike baseline mode"
            text="Which learned baseline a volume spike is scored against. This is the global default; a pattern's own override wins over it."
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
          {SPIKE_BASELINE_MODES.map((m) => (
            <option key={m.value} value={m.value}>
              {m.label}
            </option>
          ))}
        </select>
        {active && <p className="mt-1.5 text-2xs text-ink-400">{active.description}</p>}
      </FormRow>
    </SettingsCard>
  );
}
