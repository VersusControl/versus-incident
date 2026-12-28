import { useState } from "react";
import { Activity, AlertTriangle, Lock } from "lucide-react";
import { ApiError, type ServiceHealthSettings } from "@/lib/api";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import {
  CardPad,
  ConflictNotice,
  SaveButton,
  SaveErrorNotice,
  SettingsCard,
  SettingsError,
  SettingsFooter,
  SettingsSkeleton,
} from "@/components/settings/SettingsCard";
import { FormRow, NumberField } from "@/components/settings/FormControls";
import { ValueList, ValueRow } from "@/components/settings/ReadOnlyValues";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { useSettingsForm } from "@/lib/useSettingsForm";
import { useToast } from "@/components/toastContext";
import { useServiceHealthSettingsQuery, useUpdateServiceHealthSettings } from "@/lib/useServiceHealth";
import { errorSentence } from "@/lib/plainText";

function validate(settings: ServiceHealthSettings): Record<string, string> {
  const errors: Record<string, string> = {};
  if (settings.interval_seconds < 30 || settings.interval_seconds > 900) {
    errors.interval_seconds = "Use 30 to 900 seconds.";
  }
  if (settings.window_seconds < 60 || settings.window_seconds > 3600) {
    errors.window_seconds = "Use 60 to 3,600 seconds.";
  } else if (settings.window_seconds < settings.interval_seconds) {
    errors.window_seconds = "Window must be at least as long as the interval.";
  }
  return errors;
}

const CARD = {
  icon: <Activity size={15} />,
  title: "Timing",
  description: "Changes apply without a restart",
  // Named for what it holds; e2e and tests find the card by this name.
  label: "Service health timing",
};

const ALWAYS_ON = <span className="pill pill-good">Always on</span>;

export function ServiceHealthSettingsControl() {
  const toast = useToast();
  const access = useEffectiveRole();
  const settings = useServiceHealthSettingsQuery();
  const { form, setForm, dirty, reset } = useSettingsForm<ServiceHealthSettings>(settings.data);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [reloading, setReloading] = useState(false);

  const save = useUpdateServiceHealthSettings({
    onSuccess: (saved) => {
      reset(saved);
      setSaveError(null);
      toast.push({ tone: "ok", title: "Service Health Timing saved" });
    },
    onError: (error) => setSaveError(error),
  });

  if (settings.isError) {
    return (
      <SettingsCard {...CARD}>
        <SettingsError
          error={settings.error}
          onRetry={() => settings.refetch()}
          retrying={settings.isRefetching}
          context="Couldn't load service health settings"
        />
      </SettingsCard>
    );
  }
  if (settings.isPending || !form || access.loading) {
    return <SettingsSkeleton label="Loading service health" rows={2} />;
  }

  const readOnly = access.enterprise && !access.isAdmin;
  const errors = validate(form);
  const invalid = Object.keys(errors).length > 0;
  const conflict = saveError instanceof ApiError && saveError.status === 409;

  const reload = async () => {
    setReloading(true);
    try {
      const latest = await settings.refetch();
      if (latest.data) reset(latest.data);
      setSaveError(null);
    } finally {
      setReloading(false);
    }
  };

  const diagnostic = settings.data.diagnostic && (
    <CardPad className="flex gap-2 text-xs text-sev-warning-text">
      <span role="status" className="flex gap-2">
        <AlertTriangle size={14} className="shrink-0" aria-hidden /> The saved times were not valid, so the usual ones are used. Save to replace them.
      </span>
    </CardPad>
  );

  if (readOnly) {
    return (
      <SettingsCard
        {...CARD}
        meta={
          <>
            {ALWAYS_ON}
            <span className="pill">
              <Lock size={10} aria-hidden />
              Read only
            </span>
          </>
        }
        footer={
          <div className="border-t border-ink-500/40 px-4 py-3">
            <AdminAccessNotice reason={access.hasSession ? "role" : "sign-in"} />
          </div>
        }
      >
        {diagnostic}
        <ValueList>
          <ValueRow k="Interval">{form.interval_seconds} seconds</ValueRow>
          <ValueRow k="Window">{form.window_seconds} seconds</ValueRow>
        </ValueList>
      </SettingsCard>
    );
  }

  return (
    <SettingsCard
      {...CARD}
      meta={ALWAYS_ON}
      footer={
        <>
          {conflict ? (
            <ConflictNotice onReload={reload} reloading={reloading} />
          ) : (
            saveError != null && (
              <SaveErrorNotice message={errorSentence(saveError)} />
            )
          )}
          <SettingsFooter dirty={dirty}>
            <SaveButton saving={save.isPending} disabled={!dirty || invalid} onClick={() => save.mutate(form)} />
          </SettingsFooter>
        </>
      }
    >
      {diagnostic}
      <FormRow
        label="Interval"
        htmlFor="service-health-interval"
        help="How often the assessment is refreshed, from 30 to 900 seconds"
        error={errors.interval_seconds}
        errorId="service-health-interval-error"
      >
        <NumberField
          id="service-health-interval"
          unit="s"
          min={30}
          max={900}
          step={1}
          value={form.interval_seconds}
          aria-invalid={Boolean(errors.interval_seconds)}
          aria-describedby={errors.interval_seconds ? "service-health-interval-error" : undefined}
          onChange={(event) => setForm({ ...form, interval_seconds: Number(event.target.value) })}
        />
      </FormRow>
      <FormRow
        label="Window"
        htmlFor="service-health-window"
        help="How much recent data is checked, from 60 to 3,600 seconds"
        error={errors.window_seconds}
        errorId="service-health-window-error"
      >
        <NumberField
          id="service-health-window"
          unit="s"
          min={60}
          max={3600}
          step={1}
          value={form.window_seconds}
          aria-invalid={Boolean(errors.window_seconds)}
          aria-describedby={errors.window_seconds ? "service-health-window-error" : undefined}
          onChange={(event) => setForm({ ...form, window_seconds: Number(event.target.value) })}
        />
      </FormRow>
    </SettingsCard>
  );
}
