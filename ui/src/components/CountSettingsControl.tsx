import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { CalendarRange } from "lucide-react";
import { api, type CountSettings, type CountWindow } from "@/lib/api";
import { COUNT_WINDOW_LABELS } from "@/lib/countWindow";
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

// COUNT_WINDOWS are the lookbacks every incident-count surface can be bounded
// to, in the order they are offered. "All time" keeps the historical behaviour
// for anyone who wants it.
const COUNT_WINDOWS: {
  value: CountWindow;
  description: string;
}[] = [
  { value: "24h", description: "The last day only" },
  { value: "7d", description: "A week of load, the usual on-call horizon" },
  { value: "30d", description: "A month of load" },
  { value: "90d", description: "A quarter of load" },
  { value: "all", description: "Every incident ever recorded; the total only grows" },
];

const CARD = {
  icon: <CalendarRange size={15} />,
  title: "Count window",
  description: "Header badge, Now tiles and Incidents tabs",
};

// CountSettingsControl — the runtime panel for how far back incident COUNTS
// look. One setting drives every count surface (the header badge, the Now
// tiles, the Incidents origin/status tabs), so they can never disagree.
export function CountSettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const canChange = usePermission("incidents:act");

  const settings = useQuery({
    queryKey: ["count-settings"],
    queryFn: api.getCountSettings,
    staleTime: 30_000,
  });

  const { form, setForm, dirty, reset } = useSettingsForm<CountSettings>(settings.data);

  const save = useMutation({
    mutationFn: (s: CountSettings) => api.updateCountSettings(s),
    onSuccess: (saved) => {
      reset(saved);
      qc.setQueryData(["count-settings"], saved);
      // Every count surface is now stale — they all read this window.
      qc.invalidateQueries({ queryKey: ["incidents"] });
      qc.invalidateQueries({ queryKey: ["incident-index"] });
      toast.push({ tone: "ok", title: "Count window saved" });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Couldn't save the count window",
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
          context="Couldn't load count settings"
        />
      </SettingsCard>
    );
  }
  if (settings.isLoading || !form) {
    return <SettingsSkeleton label="Loading incident counts" rows={1} />;
  }

  if (!canChange) {
    const saved = settings.data ?? form;
    return (
      <SettingsCard {...CARD} meta={<ReadOnlyPill />}>
        <ValueList>
          <ValueRow k="Count incidents from">
            {COUNT_WINDOW_LABELS[saved.window]?.long ?? saved.window}
          </ValueRow>
        </ValueList>
      </SettingsCard>
    );
  }

  const active = COUNT_WINDOWS.find((o) => o.value === form.window);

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
        label="Count incidents from"
        htmlFor="count-window"
        help="Counts older than this are left out"
        info={
          <InfoHint
            label="About the incident count window"
            text="How far back the incident counts look. Applies to the header badge, the Now tiles and the Incidents tabs together, so no two surfaces disagree."
          />
        }
      >
        <select
          id="count-window"
          className={`${SETTINGS_INPUT} max-w-xs`}
          value={form.window}
          onChange={(e) =>
            setForm((f) => (f ? { ...f, window: e.target.value as CountWindow } : f))
          }
        >
          {COUNT_WINDOWS.map((o) => (
            <option key={o.value} value={o.value}>
              {COUNT_WINDOW_LABELS[o.value].long}
            </option>
          ))}
        </select>
        {active && <p className="mt-1.5 text-2xs text-ink-400">{active.description}</p>}
      </FormRow>
    </SettingsCard>
  );
}
