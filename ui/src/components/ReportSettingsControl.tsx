import { useMemo } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FileBarChart, Info } from "lucide-react";
import { api, type ReportSettings } from "@/lib/api";
import { configuredDisabledHint, REPORT_WINDOWS } from "@/lib/reportAnalytics";
import {
  detectLocalZone,
  resolveTimezone,
  scheduleSummary,
  timezoneKind,
} from "@/lib/reportSchedule";
import { InfoHint } from "@/components/InfoHint";
import {
  SaveButton,
  SettingsCard,
  SettingsError,
  SettingsFooter,
  SettingsSkeleton,
} from "@/components/settings/SettingsCard";
import {
  FormRow,
  NumberField,
  SETTINGS_INPUT,
  SegmentedRadios,
  Switch,
} from "@/components/settings/FormControls";
import {
  EmptyValue,
  EnablePill,
  ReadOnlyPill,
  ValueList,
  ValueRow,
} from "@/components/settings/ReadOnlyValues";
import { usePermission } from "@/lib/usePermission";
import { useSettingsForm } from "@/lib/useSettingsForm";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

// INCIDENT_REPORT_DOCS is the docsify docs page the info icon points to. The
// docs site uses hash routing, so the route `/agent/incident-report` resolves
// to this URL (the Document Engineer owns the page content in src/).
const INCIDENT_REPORT_DOCS =
  "https://docs.versusincident.com/#/agent/incident-report";

const CARD = {
  icon: <FileBarChart size={15} />,
  title: "Report",
  description: "Content and delivery of the incident report",
};

// ReportSettingsControl — the OSS runtime settings panel for the incidents
// analytics report. It reads/writes the NON-SECRET report settings store via
// GET/PUT /api/admin/reports/settings (gateway secret, like the rest of the
// OSS admin surface). There are NO secret inputs — report settings carry
// none. Toggling enable here flips whether the Incidents-page "Report" action
// is shown (surfaced through the capabilities probe), so a save invalidates it.
export function ReportSettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const canChange = usePermission("runtime:manage");

  const settings = useQuery({
    queryKey: ["report-settings"],
    queryFn: api.getReportSettings,
    staleTime: 30_000,
  });
  // The channel picker offers the enabled channels from the capabilities probe.
  const cap = useQuery({
    queryKey: ["capabilities"],
    queryFn: api.capabilities,
    staleTime: 60_000,
  });

  const { form, setForm, dirty, reset } = useSettingsForm<ReportSettings>(settings.data);

  // The browser's IANA zone is stable for the session; resolve it once.
  const localZone = useMemo(detectLocalZone, []);

  const save = useMutation({
    mutationFn: (s: ReportSettings) => api.updateReportSettings(s),
    onSuccess: (saved) => {
      reset(saved);
      qc.setQueryData(["report-settings"], saved);
      qc.invalidateQueries({ queryKey: ["capabilities"] });
      toast.push({ tone: "ok", title: "Report settings saved" });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Couldn't save report settings",
        description: errorSentence(err),
      });
    },
  });

  // Error first: on a failed load `form` is still null, so a `!form` check
  // ahead of this one would show the skeleton forever.
  if (settings.isError) {
    return (
      <SettingsCard {...CARD}>
        <SettingsError
          error={settings.error}
          onRetry={() => settings.refetch()}
          retrying={settings.isRefetching}
          context="Couldn't load report settings"
        />
      </SettingsCard>
    );
  }
  if (settings.isLoading || !form) {
    return <SettingsSkeleton label="Loading incident report" rows={4} />;
  }

  if (!canChange) {
    const saved = settings.data ?? form;
    return (
      <SettingsCard {...CARD} meta={<ReadOnlyPill />}>
        <ValueList>
          <ValueRow k="Report action"><EnablePill enabled={saved.enable} /></ValueRow>
          <ValueRow k="Report title">{saved.title || "Incident report"}</ValueRow>
          <ValueRow k="Default channel">{saved.default_channel || <EmptyValue />}</ValueRow>
          <ValueRow k="Default window">
            {REPORT_WINDOWS.find((w) => w.value === saved.default_window)?.label ?? saved.default_window}
          </ValueRow>
          <ValueRow k="Include charts"><EnablePill enabled={saved.include_chart} /></ValueRow>
          <ValueRow k="Rate limit">
            {saved.rate_per_minute > 0 ? `${saved.rate_per_minute} per minute` : "No limit"}
          </ValueRow>
          <ValueRow k="Daily delivery"><EnablePill enabled={saved.schedule_enabled} /></ValueRow>
          {saved.schedule_enabled && (
            <>
              <ValueRow k="Send time">{saved.send_time}</ValueRow>
              <ValueRow k="Time zone">{saved.timezone || "UTC"}</ValueRow>
            </>
          )}
        </ValueList>
      </SettingsCard>
    );
  }

  const channels = cap.data?.report?.channels ?? [];
  const disabledHint = configuredDisabledHint(cap.data);
  const set = <K extends keyof ReportSettings>(key: K, value: ReportSettings[K]) =>
    setForm((f) => (f ? { ...f, [key]: value } : f));

  const tzKind = timezoneKind(form.timezone);
  // The displayed zone is the stored IANA name when Local is selected, else the
  // freshly detected browser zone the operator would switch to.
  const displayZone = tzKind === "local" ? form.timezone : localZone;
  const scheduleOff = !form.schedule_enabled;

  return (
    <SettingsCard
      {...CARD}
      footer={
        <SettingsFooter dirty={dirty}>
          <SaveButton
            testId="report-settings-save"
            saving={save.isPending}
            onClick={() => save.mutate({ ...form, title: form.title.trim() })}
          />
        </SettingsFooter>
      }
    >
      <FormRow
        label="Report action"
        htmlFor="rs-enable"
        align="center"
        help="Shows Report on the Incidents page"
        info={
          <InfoHint
            label="About the Incidents report"
            text="A shareable analytics dashboard over a time window — incident volume, severity breakdown and trend."
            href={INCIDENT_REPORT_DOCS}
            linkLabel="Read the incident report docs"
          />
        }
      >
        <Switch id="rs-enable" checked={form.enable} onChange={(v) => set("enable", v)} />
      </FormRow>

      <FormRow label="Report title" htmlFor="rs-title" help="Shown at the top of the report image">
        <input
          id="rs-title"
          type="text"
          data-testid="report-title"
          className={`${SETTINGS_INPUT} max-w-md`}
          maxLength={80}
          placeholder="Incident report"
          value={form.title}
          onChange={(e) => set("title", e.target.value)}
        />
      </FormRow>

      <FormRow label="Default channel" htmlFor="rs-default-channel" help="Where the report goes by default">
        <select
          id="rs-default-channel"
          className={`${SETTINGS_INPUT} max-w-xs`}
          value={form.default_channel}
          onChange={(e) => set("default_channel", e.target.value)}
        >
          <option value="">(none)</option>
          {channels.map((c) => (
            <option key={c} value={c}>
              {c}
            </option>
          ))}
          {/* Preserve a stored channel that isn't currently enabled so the
              select doesn't silently drop it. */}
          {form.default_channel && !channels.includes(form.default_channel) && (
            <option value={form.default_channel}>{form.default_channel} (off)</option>
          )}
        </select>
        {disabledHint && (
          <p
            data-testid="report-configured-disabled-hint"
            className="mt-1.5 flex items-start gap-1.5 text-2xs text-ink-400"
          >
            <Info size={12} className="mt-0.5 shrink-0" aria-hidden />
            {disabledHint}
          </p>
        )}
      </FormRow>

      <FormRow label="Default window" htmlFor="rs-default-window" help="Time range the report covers">
        <select
          id="rs-default-window"
          className={`${SETTINGS_INPUT} max-w-xs`}
          value={form.default_window}
          onChange={(e) => set("default_window", e.target.value)}
        >
          {REPORT_WINDOWS.map((w) => (
            <option key={w.value} value={w.value}>
              {w.label}
            </option>
          ))}
        </select>
      </FormRow>

      <FormRow label="Include charts" htmlFor="rs-include-chart" align="center" help="Adds volume and severity charts">
        <Switch id="rs-include-chart" checked={form.include_chart} onChange={(v) => set("include_chart", v)} />
      </FormRow>

      <FormRow label="Rate limit" htmlFor="rs-rate" help="Renders per minute, 0 means no limit">
        <NumberField
          id="rs-rate"
          unit="/min"
          min={0}
          value={form.rate_per_minute}
          onChange={(e) => set("rate_per_minute", Math.max(0, Number(e.target.value) || 0))}
        />
      </FormRow>

      <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 bg-surface-raised/40 px-4 py-2">
        <h4 className="text-2xs font-medium uppercase tracking-wider text-ink-300">Scheduled delivery</h4>
        <span className="flex flex-wrap items-center gap-2 text-2xs text-ink-300">
          {!scheduleOff && scheduleSummary(form.send_time, form.timezone, form.default_window)}
          <span className={`pill ${scheduleOff ? "" : "pill-good"}`}>{scheduleOff ? "Off" : "On"}</span>
        </span>
      </div>

      <FormRow label="Daily delivery" htmlFor="rs-schedule" align="center" help="Sends the report once a day">
        <Switch
          id="rs-schedule"
          testId="report-schedule-enabled"
          checked={form.schedule_enabled}
          onChange={(v) => set("schedule_enabled", v)}
        />
      </FormRow>

      <fieldset
        disabled={scheduleOff}
        aria-label="Schedule"
        className="m-0 min-w-0 divide-y divide-ink-500/30 border-0 p-0"
      >
        <FormRow label="Send time" htmlFor="rs-send-time" help="Time of day the report is sent">
          <input
            id="rs-send-time"
            type="time"
            data-testid="report-send-time"
            className={`${SETTINGS_INPUT} w-32 tabular-nums`}
            value={form.send_time}
            disabled={scheduleOff}
            onChange={(e) => set("send_time", e.target.value)}
          />
        </FormRow>

        <FormRow
          label="Time zone"
          labelId="rs-timezone-label"
          help={
            <>
              Local uses your browser time zone <span>({displayZone})</span>
            </>
          }
        >
          <SegmentedRadios
            name="rs-timezone"
            labelledBy="rs-timezone-label"
            disabled={scheduleOff}
            value={tzKind}
            onChange={(kind) => set("timezone", resolveTimezone(kind, localZone))}
            options={[
              { value: "utc", label: "UTC", testId: "report-timezone-utc" },
              { value: "local", label: "Local", testId: "report-timezone-local" },
            ]}
          />
        </FormRow>
      </fieldset>

      {form.schedule_enabled && !form.enable && (
        <p className="px-4 py-2.5 text-2xs text-sev-warning-text">
          The schedule is inactive until the incidents report is enabled above.
        </p>
      )}
    </SettingsCard>
  );
}
