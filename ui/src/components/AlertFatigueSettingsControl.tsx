import { useEffect, useMemo, useRef, useState } from "react";
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import clsx from "clsx";
import {
  ArrowRight,
  BellOff,
  ChevronDown,
  ChevronRight,
  Eye,
  EyeOff,
  Info,
  Layers,
  Loader2,
  Network,
  Plus,
  Trash2,
} from "lucide-react";

import {
  ApiError,
  api,
  type AlertFatigueCorrelationGroup,
  type AlertFatigueCustomChannel,
  type AlertFatigueDependencyEdge,
} from "@/lib/api";
import {
  CUSTOM_CHANNEL_SPECS,
  CUSTOM_CHANNEL_TYPES,
  buildCustomChannelPut,
  canSaveCustomChannel,
  customChannelLabel,
  customFieldSetLabel,
  initialCustomChannelValues,
} from "@/lib/alertFatigueChannel";
import { REVIEW_LABEL, savedToast, saveError } from "@/lib/alertFatigueSettings";
import { alertService, displayService, fmtAbs, fmtRel, fmtWindowEnd } from "@/lib/format";
import { adminGateState } from "@/lib/role";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { SeverityBadge } from "@/components/SeverityBadge";
import { ChannelIcon } from "@/components/ChannelIcon";
import { EmptyState } from "@/components/feedback";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { CardPad, SettingsCard, SettingsFooter } from "@/components/settings/SettingsCard";
import { FormRow, NumberField, SETTINGS_INPUT, Switch } from "@/components/settings/FormControls";
import { SkRows } from "@/components/Skeleton";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";
import { passwordRequiredMessage } from "@/lib/agentChannels";

// AlertFatigueSettingsControl — the Admin-page home for all alert-fatigue
// CONFIGURATION. It consolidates the fatigue-channel form, the same-service
// correlation config, and the dependency-aware suppression config into three
// self-gating cards, mirroring the AgentAISettingsControl /
// AgentChannelsSettingsControl siblings.
//
// Gated exactly like those siblings on the caller's effective RBAC role
// (useEffectiveRole → adminGateState): community renders the Enterprise upsell,
// a signed-out operator is asked to sign in, a viewer/responder gets the
// read-only "requires admin" notice, and only admin/owner reach the live
// controls. Every endpoint is enterprise + runtime:manage gated server-side.
//
// The fatigue channel has one model: fatigued ("spam") alerts are SUPPRESSED
// (dropped) by default, and are only sent somewhere when an operator turns on
// "Send fatigued alerts to a channel" and configures the channel here.

const PAGE_SIZE = 50;

// PROXY_FIELD is pulled out of the per-channel field grid onto its own line: it
// is a switch that routes the fatigue channel through the server's shared proxy,
// not a value. When ON it reveals what "proxy" means (see ProxyReference).
const PROXY_FIELD = "use_proxy";

export function AlertFatigueSettingsControl() {
  const access = useEffectiveRole();
  const gate = adminGateState({
    loading: access.loading,
    enterprise: access.enterprise,
    hasSession: access.hasSession,
    isAdmin: access.isAdmin,
  });

  if (gate === "loading") {
    return (
      <ChannelCard>
        <CardPad>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Checking access…
          </div>
        </CardPad>
      </ChannelCard>
    );
  }
  if (gate === "locked") {
    return (
      <ChannelCard muted>
        <CardPad>
          <LockedBody />
        </CardPad>
      </ChannelCard>
    );
  }
  if (gate === "sign-in" || gate === "read-only") {
    return (
      <ChannelCard>
        <CardPad>
          <AdminAccessNotice reason={gate === "sign-in" ? "sign-in" : "role"} />
        </CardPad>
      </ChannelCard>
    );
  }

  return <SettingsBody key={access.org ?? ""} />;
}

// SettingsBody — the live control: three cards, the fatigue channel,
// correlation and dependencies, each with its own endpoint and save.
function SettingsBody() {
  return (
    <>
      <section data-testid="alert-fatigue-channel-config" className="space-y-4">
        <FatigueChannelForm />
      </section>
      <CorrelationSection />
      <DependencySection />
    </>
  );
}

// ChannelCard is the Fatigue channel card every channel state renders in.
function ChannelCard({
  children,
  meta,
  footer,
  muted,
}: {
  children: React.ReactNode;
  meta?: React.ReactNode;
  footer?: React.ReactNode;
  muted?: boolean;
}) {
  return (
    <SettingsCard
      testId="alert-fatigue-custom-channel"
      icon={<BellOff size={15} />}
      title="Fatigue channel"
      description="Send alerts marked as spam to a channel instead of dropping them"
      meta={meta}
      footer={footer}
      muted={muted}
    >
      {children}
    </SettingsCard>
  );
}

// ---------------------------------------------------------------------------
// Fatigue channel form
// ---------------------------------------------------------------------------

// FatigueChannelForm is the single "Send fatigued alerts to a channel" surface.
// Fatigued ("spam") alerts are SUPPRESSED (dropped) by default; only when the
// operator turns the toggle on and configures a channel are they sent there.
// The form picks a channel type and fills its fields (secrets masked, showing
// "set" when already stored and only re-sent when a new value is typed). A blank
// secret preserves the stored one — the UI never receives or re-renders a raw
// secret.
function FatigueChannelForm() {
  const qc = useQueryClient();
  const toast = useToast();

  const q = useQuery({
    queryKey: ["alert-fatigue-custom-channel"],
    queryFn: api.getAlertFatigueCustomChannel,
    retry: false,
  });

  if (q.isPending) {
    return (
      <ChannelCard>
        <CardPad>
          <span role="status" className="inline-flex items-center gap-2 text-2xs text-ink-400">
            <Loader2 size={12} className="animate-spin" aria-hidden />
            Reading fatigue channel…
          </span>
        </CardPad>
      </ChannelCard>
    );
  }
  if (q.isError || !q.data) {
    const s = q.error instanceof ApiError ? q.error.status : null;
    // 503: no Postgres backend — a fatigue channel cannot be stored, so fatigued
    // alerts are suppressed. Surface it as an informational note, not an error.
    if (s === 503) {
      return (
        <ChannelCard>
          <CardPad className="text-2xs text-ink-400">
            <span data-testid="alert-fatigue-custom-unavailable">
              Connect a Postgres database to send repeated (“spam”)
              alerts to a channel. Until then they are not sent.
            </span>
          </CardPad>
        </ChannelCard>
      );
    }
    return (
      <ChannelCard>
        <CardPad className="flex items-center justify-between gap-3 text-xs">
          <span className="text-sev-critical">
            {errorSentence(q.error, "Couldn't read the fatigue channel.")}
          </span>
          <button className="btn" onClick={() => q.refetch()}>
            Retry
          </button>
        </CardPad>
      </ChannelCard>
    );
  }

  return (
    <FatigueChannelBody
      view={q.data}
      onSaved={(data) => {
        qc.setQueryData(["alert-fatigue-custom-channel"], data);
        toast.push({ title: "Fatigue channel saved", tone: "ok" });
      }}
      onDisabled={(data) => {
        qc.setQueryData(["alert-fatigue-custom-channel"], data);
        toast.push({ title: "Alerts marked as spam are no longer sent", tone: "ok" });
      }}
      onCleared={() => {
        qc.invalidateQueries({ queryKey: ["alert-fatigue-custom-channel"] });
        toast.push({ title: "Fatigue channel cleared", tone: "ok" });
      }}
      onError={(msg) =>
        toast.push({ title: "Couldn't update fatigue channel", description: msg, tone: "error" })
      }
    />
  );
}

// FatigueChannelBody — the populated form. Split out so the local form state
// sits below the data-loading guard (no conditional hooks). Its secret inputs
// are transient React state, never persisted to browser storage.
//
// The header toggle IS the enable: sending = configured && enabled. Turning it
// OFF while a channel is configured PUTs enabled:false (preserving the saved
// config + secrets), so fatigued alerts are suppressed but the channel can be
// resumed later without re-entering the token. Fully removing the channel is the
// separate "Remove channel" (DELETE) action.
function FatigueChannelBody({
  view,
  onSaved,
  onDisabled,
  onCleared,
  onError,
}: {
  view: AlertFatigueCustomChannel;
  onSaved: (data: AlertFatigueCustomChannel) => void;
  onDisabled: (data: AlertFatigueCustomChannel) => void;
  onCleared: () => void;
  onError: (msg: string) => void;
}) {
  const configured = !!view.configured;
  const sending = configured && (view.enabled ?? false);
  const initialType = (configured && view.channel_type) || "slack";
  const [open, setOpen] = useState<boolean>(sending);
  const [channelType, setChannelType] = useState<string>(initialType);
  const [values, setValues] = useState<Record<string, string>>(() =>
    initialCustomChannelValues(initialType, view),
  );
  const [reveal, setReveal] = useState<Record<string, boolean>>({});

  // Seed the form on initial load and whenever the AUTHORITATIVE stored channel
  // type changes (a fresh save configures one, "Remove channel" clears it, or an
  // out-of-band change swaps it) — but NOT on every `view` update. A background
  // refetch (window refocus, query invalidation) returns an equivalent view with
  // the SAME stored type; re-seeding on that would wipe whatever the operator is
  // typing. The masked-secret "Set" hint reads from `view` at render time, so it
  // keeps tracking the latest stored state independent of this seed.
  const seededTypeRef = useRef<string | null>(null);
  useEffect(() => {
    const storedType = (view.configured && view.channel_type) || null;
    if (seededTypeRef.current === storedType) return;
    seededTypeRef.current = storedType;
    const t = storedType || channelType;
    setChannelType(t);
    setValues(initialCustomChannelValues(t, view));
    setReveal({});
    setOpen(!!view.configured && (view.enabled ?? false));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [view]);

  const save = useMutation({
    mutationFn: () =>
      api.setAlertFatigueCustomChannel(
        buildCustomChannelPut(channelType, true, values),
      ),
    onSuccess: (data) => onSaved(data),
    onError: (err) => {
      if (!passwordRequiredMessage(err)) onError(errorSentence(err)); // that one is shown at the password field
    },
  });

  // disable stops sending without discarding the saved channel: PUT
  // enabled:false with a blank config preserves every stored secret.
  const disable = useMutation({
    mutationFn: () =>
      api.setAlertFatigueCustomChannel({
        channel_type: view.channel_type ?? channelType,
        enabled: false,
        config: {},
      }),
    onSuccess: (data) => onDisabled(data),
    onError: (err) => onError(errorSentence(err)),
  });

  const clear = useMutation({
    mutationFn: () => api.deleteAlertFatigueCustomChannel(),
    onSuccess: () => onCleared(),
    onError: (err) => onError(errorSentence(err)),
  });

  const busy = save.isPending || disable.isPending || clear.isPending;
  const spec = CUSTOM_CHANNEL_SPECS[channelType] ?? [];
  const sameType = configured && view.channel_type === channelType;
  const canSave = !busy && canSaveCustomChannel(channelType, values, view);

  // "Use proxy" renders on its OWN line below the field grid (not inline), and
  // reveals the proxy reference when checked. gridFields is every other field;
  // proxyField is the toggle when this channel type supports it.
  const proxyField = spec.find((f) => f.name === PROXY_FIELD);
  const gridFields = spec.filter((f) => f.name !== PROXY_FIELD);
  const proxyOn = values[PROXY_FIELD] === "true";

  // The header toggle: turning ON reveals the form (and resumes a saved-but-
  // disabled channel by keeping it open for Save); turning OFF suppresses.
  const onToggle = () => {
    if (busy) return;
    const next = !open;
    setOpen(next);
    if (!next && configured) {
      // Was sending → stop sending, preserve the saved config.
      disable.mutate();
    }
  };

  const onTypeChange = (t: string) => {
    setChannelType(t);
    setValues(initialCustomChannelValues(t, view));
    setReveal({});
  };

  return (
    <ChannelCard
      meta={
        configured && (
          <span className="pill pill-accent" data-testid="alert-fatigue-custom-status">
            {view.enabled ? "Channel active" : "Channel off"}:{" "}
            {customChannelLabel(view.channel_type ?? "")}
          </span>
        )
      }
      footer={
        open && (
          <SettingsFooter>
            {configured && (
              <button
                type="button"
                className="btn max-lg:h-10"
                data-testid="alert-fatigue-custom-clear"
                disabled={busy}
                onClick={() => clear.mutate()}
                title="Remove the fatigue channel. Alerts marked as spam are then not sent."
              >
                Remove channel
              </button>
            )}
            <button
              type="button"
              className="btn btn-primary max-lg:h-10"
              data-testid="alert-fatigue-custom-save"
              disabled={!canSave}
              onClick={() => save.mutate()}
            >
              {save.isPending ? "Saving…" : "Save channel"}
            </button>
          </SettingsFooter>
        )
      }
    >
      <FormRow
        label="Send to a channel"
        htmlFor="alert-fatigue-send"
        align="center"
        help={<span data-testid={open ? undefined : "alert-fatigue-suppress-note"}>When off, alerts marked as spam are not sent</span>}
      >
        <Switch
          button
          id="alert-fatigue-send"
          checked={open}
          disabled={busy}
          testId="alert-fatigue-send-toggle"
          onChange={onToggle}
        />
      </FormRow>

      {open && (
        <>
          <FormRow label="Channel type" labelId="alert-fatigue-type-label" help="One channel receives them">
            <div
              role="tablist"
              aria-labelledby="alert-fatigue-type-label"
              data-testid="alert-fatigue-custom-type"
              className="inline-flex max-w-full flex-wrap gap-0.5 rounded-control border border-ink-500 p-0.5"
            >
              {CUSTOM_CHANNEL_TYPES.map((t) => {
                const active = t === channelType;
                const isConfigured = configured && view.channel_type === t;
                return (
                  <button
                    key={t}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    disabled={busy}
                    onClick={() => onTypeChange(t)}
                    className={clsx(
                      "inline-flex items-center gap-1.5 rounded px-2.5 py-1 text-xs max-lg:py-2",
                      active
                        ? "bg-surface-raised text-ink-50 shadow-card"
                        : "text-ink-300 hover:text-ink-100",
                    )}
                  >
                    <ChannelIcon id={t} size={13} />
                    {customChannelLabel(t)}
                    {isConfigured && (
                      <span
                        className="size-1.5 rounded-full bg-link"
                        aria-label="configured channel"
                      />
                    )}
                  </button>
                );
              })}
            </div>
          </FormRow>

          {/* One row per field; one schema drives every type. */}
          <div data-testid="alert-fatigue-custom-fields" className="divide-y divide-ink-500/30">
            {gridFields.map((f) => {
              const inputId = `alert-fatigue-custom-field-${f.name}`;
              if (f.bool) {
                return (
                  <FormRow key={f.name} label={f.label} htmlFor={inputId} align="center">
                    <Switch
                      id={inputId}
                      testId={inputId}
                      checked={values[f.name] === "true"}
                      disabled={busy}
                      onChange={(on) => setValues((v) => ({ ...v, [f.name]: on ? "true" : "false" }))}
                    />
                  </FormRow>
                );
              }
              const stored = sameType ? view.fields?.[f.name] : undefined;
              const revealed = !!reveal[f.name];
              const error = f.name === "password" && !values.password?.trim() ? passwordRequiredMessage(save.error) : null;
              const errorId = `${inputId}-error`;
              return (
                <FormRow
                  key={f.name}
                  htmlFor={inputId}
                  label={
                    <>
                      {f.label}
                      {f.required && (
                        <span className="ml-1 text-sev-critical" aria-hidden>
                          *
                        </span>
                      )}
                    </>
                  }
                  error={error ?? undefined}
                  errorId={errorId}
                  help={f.secret && !error ? customFieldSetLabel(!!stored?.set, stored?.hint ?? "") : undefined}
                >
                  <div className="relative max-w-md">
                    <input
                      id={inputId}
                      data-testid={inputId}
                      type={f.secret && !revealed ? "password" : "text"}
                      autoComplete="off"
                      aria-invalid={error ? true : undefined}
                      aria-describedby={error ? errorId : undefined}
                      placeholder={f.secret && stored?.set && !error ? "•••• stored" : ""}
                      value={values[f.name] ?? ""}
                      disabled={busy}
                      onChange={(e) => setValues((v) => ({ ...v, [f.name]: e.target.value }))}
                      className={clsx(SETTINGS_INPUT, f.secret && "pr-9")}
                    />
                    {f.secret && (
                      <button
                        type="button"
                        aria-label={revealed ? `Hide ${f.label}` : `Show ${f.label}`}
                        aria-pressed={revealed}
                        className="absolute right-1 top-1/2 -translate-y-1/2 rounded-control p-1.5 text-ink-300 hover:bg-ink-600 hover:text-ink-100"
                        onClick={() => setReveal((r) => ({ ...r, [f.name]: !r[f.name] }))}
                      >
                        {revealed ? <EyeOff size={13} aria-hidden /> : <Eye size={13} aria-hidden />}
                      </button>
                    )}
                  </div>
                </FormRow>
              );
            })}
          </div>

          {/* Use proxy — its own row after the fields. When on it reveals the
              proxy reference. Only proxy-capable types (telegram/lark/viber)
              carry the field. */}
          {proxyField && (
            <FormRow
              label={proxyField.label}
              htmlFor={`alert-fatigue-custom-field-${PROXY_FIELD}`}
              align="center"
              help="Sends through the shared proxy config"
            >
              <Switch
                id={`alert-fatigue-custom-field-${PROXY_FIELD}`}
                testId={`alert-fatigue-custom-field-${PROXY_FIELD}`}
                checked={proxyOn}
                disabled={busy}
                onChange={(on) => setValues((v) => ({ ...v, [PROXY_FIELD]: on ? "true" : "false" }))}
              />
            </FormRow>
          )}
          {proxyField && proxyOn && (
            <CardPad>
              <ProxyReference />
            </CardPad>
          )}
        </>
      )}
    </ChannelCard>
  );
}

// ProxyReference is the read-only reveal shown when the fatigue channel's "Use
// proxy" is on. Like the notification channels, the fatigue channel carries only
// the use_proxy BOOLEAN — it routes through the deployment-level `proxy:` config
// (URL / username / password), shared by every channel with proxy on and set at
// deploy time. So this reveals WHERE the proxy settings live and that they are
// not editable at runtime, rather than fabricating per-channel proxy fields.
function ProxyReference() {
  return (
    <div className="flex items-start gap-2 rounded-control border border-ink-600/60 bg-ink-800/40 p-2.5 text-2xs text-ink-300">
      <Info size={13} className="mt-0.5 shrink-0 text-ink-400" aria-hidden />
      <div className="space-y-1">
        <p className="text-ink-200">
          This channel sends through the server's shared proxy.
        </p>
        <p>
          The proxy endpoint and credentials come from the deployment-level{" "}
          <code className="rounded bg-ink-700/70 px-1 font-mono text-ink-100">
            proxy:
          </code>{" "}
          config (URL, username, password), applied to every channel with proxy
          turned on. It is set at deploy time and is not editable here.
        </p>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Shared building blocks for the correlation and dependency cards
// ---------------------------------------------------------------------------

// useSecondsDraft holds a seconds field's draft against the stored value: the
// card footer's "Unsaved changes" cue and Apply follow it. The draft is null
// until the user types, so the field shows the stored value from the first
// frame and no cue flashes on load; reset() drops it (after a save, or when
// the card's switch is turned off).
function useSecondsDraft(stored: number) {
  const storedText = stored ? String(stored) : "";
  const [draft, setDraft] = useState<string | null>(null);
  useEffect(() => {
    setDraft(null);
  }, [stored]);
  const raw = draft ?? storedText;
  const parsed = Number(raw);
  const valid = raw.trim() !== "" && Number.isInteger(parsed) && parsed > 0;
  const changed = valid && parsed !== stored;
  return {
    raw,
    setRaw: setDraft,
    reset: () => setDraft(null),
    parsed,
    valid,
    changed,
    dirty: draft !== null && draft !== storedText,
  };
}

// SecondsRow is a labelled seconds input with a read-only "effective" echo of
// the value the interceptor actually applies. Its Apply sits in the card
// footer.
function SecondsRow({
  label,
  help,
  draft,
  effective,
  saving,
  inputTestId,
}: {
  label: string;
  help: string;
  draft: ReturnType<typeof useSecondsDraft>;
  effective: number;
  saving: boolean;
  inputTestId: string;
}) {
  return (
    <FormRow label={label} htmlFor={inputTestId} help={help}>
      <div className="flex flex-wrap items-center gap-3">
        <NumberField
          id={inputTestId}
          data-testid={inputTestId}
          unit="s"
          min={1}
          className="w-40"
          value={draft.raw}
          disabled={saving}
          onChange={(e) => draft.setRaw(e.target.value)}
        />
        <span className="text-2xs text-ink-400">
          Effective: <span className="tabular-nums text-ink-200">{effective}s</span>
        </span>
      </div>
    </FormRow>
  );
}

// ApplyFooter is the footer of a card whose switch saves on change and whose
// seconds field applies on demand.
function ApplyFooter({
  draft,
  saving,
  applyTestId,
  onApply,
}: {
  draft: ReturnType<typeof useSecondsDraft>;
  saving: boolean;
  applyTestId: string;
  onApply: (seconds: number) => void;
}) {
  return (
    <SettingsFooter dirty={draft.dirty}>
      <button
        type="button"
        className="btn btn-primary max-lg:h-10"
        data-testid={applyTestId}
        disabled={saving || !draft.changed}
        onClick={() => draft.valid && onApply(draft.parsed)}
      >
        Apply
      </button>
    </SettingsFooter>
  );
}

// Band is a sub-group divider inside a card body (a table title and count).
function Band({ title, count }: { title: string; count?: string }) {
  return (
    <div className="flex items-center justify-between gap-3 bg-surface-raised/40 px-4 py-2">
      <h4 className="text-2xs font-medium uppercase tracking-wider text-ink-300">{title}</h4>
      {count && <span className="text-2xs tabular-nums text-ink-300">{count}</span>}
    </div>
  );
}

const SAVES_ON_CHANGE = <span className="text-2xs text-ink-300">Switch saves on change</span>;

function CardState({ loading, error, onRetry, what }: { loading: boolean; error: unknown; onRetry: () => void; what: string }) {
  if (loading) {
    return (
      <CardPad>
        <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
          <Loader2 size={14} className="animate-spin" aria-hidden />
          Reading {what}…
        </div>
      </CardPad>
    );
  }
  return (
    <CardPad className="flex items-center justify-between gap-3 text-xs">
      <span className="text-sev-critical">
        {errorSentence(error, `Couldn't read ${what}.`)}
      </span>
      <button className="btn" onClick={onRetry}>
        Retry
      </button>
    </CardPad>
  );
}

function ErrorLine({ text }: { text: string }) {
  return (
    <CardPad className="py-2.5 text-2xs text-sev-critical">
      <span role="status">{text}</span>
    </CardPad>
  );
}

// ---------------------------------------------------------------------------
// Correlation (same-service grouping)
// ---------------------------------------------------------------------------

const REVIEW_IS_ON = `"${REVIEW_LABEL}" is on. Every alert is sent until you mark it as spam.`;

// useFatigueState reads the settings of the Alert fatigue page. While alerts are
// reviewed before they are marked as spam, groups and dependencies hold nothing back.
function useFatigueState(): { off: boolean; reviewing: boolean } {
  const config = useQuery({
    queryKey: ["alert-fatigue-config"],
    queryFn: () => api.getAlertFatigueConfig(),
    retry: false,
  });
  const known = config.isError ? undefined : config.data;
  return { off: known?.enabled === false, reviewing: Boolean(known?.enabled && known.pending_review) };
}

function CorrelationSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const { off, reviewing } = useFatigueState();
  const [msg, setMsg] = useState<string | null>(null);

  const corr = useQuery({
    queryKey: ["alert-fatigue-correlation"],
    queryFn: api.getAlertFatigueCorrelation,
    retry: false,
  });

  const save = useMutation({
    mutationFn: (body: {
      correlation_enabled?: boolean;
      correlation_window_seconds?: number;
    }) => api.setAlertFatigueCorrelation(body),
    onMutate: () => qc.cancelQueries({ queryKey: ["alert-fatigue-correlation"] }),
    onSuccess: (data) => {
      qc.setQueryData(["alert-fatigue-correlation"], data);
      setMsg(null);
      toast.push(savedToast("Alert groups saved", !off));
    },
    onError: (err: unknown) => {
      setMsg(saveError(err));
    },
  });

  const draft = useSecondsDraft(corr.data?.correlation_window_seconds ?? 0);
  const c = corr.isError ? undefined : corr.data;
  const busy = save.isPending;

  return (
    <SettingsCard
      testId="alert-fatigue-correlation"
      icon={<Layers size={15} />}
      title="Alert groups"
      description="Send only the first of several alerts from one service"
      meta={SAVES_ON_CHANGE}
      footer={
        c?.correlation_enabled && (
          <ApplyFooter
            draft={draft}
            saving={busy}
            applyTestId="alert-fatigue-correlation-window-apply"
            onApply={(seconds) =>
              save.mutate({ correlation_window_seconds: seconds })
            }
          />
        )
      }
    >
      {!c ? (
        <CardState loading={corr.isPending} error={corr.error} onRetry={() => corr.refetch()} what="alert group settings" />
      ) : (
        <>
          <FormRow
            label="Group alerts by service"
            htmlFor="alert-fatigue-correlation-switch"
            align="center"
            help={
              c.correlation_enabled && reviewing
                ? `No alerts are grouped while ${REVIEW_IS_ON} To group alerts, turn that off on the Alert fatigue page.`
                : "Alerts that name different AWS accounts, Regions, clusters, or Alertmanager or Grafana servers never group. Critical and high alerts never group either."
            }
          >
            <Switch
              button
              id="alert-fatigue-correlation-switch"
              checked={c.correlation_enabled}
              disabled={busy}
              testId="alert-fatigue-correlation-toggle"
              onChange={(on) => {
                draft.reset();
                save.mutate({ correlation_enabled: on });
              }}
            />
          </FormRow>
          {c.correlation_enabled && (
            <>
              <SecondsRow
                label="Grouping time"
                help="Later alerts join the group within this time"
                draft={draft}
                effective={c.effective_window_seconds}
                saving={busy}
                inputTestId="alert-fatigue-correlation-window"
              />
              <CorrelationGroupsList />
            </>
          )}
          {msg && <ErrorLine text={msg} />}
        </>
      )}
    </SettingsCard>
  );
}

function CorrelationGroupsList() {
  const q = useInfiniteQuery({
    queryKey: ["alert-fatigue-correlation-groups"],
    queryFn: ({ pageParam }) =>
      api.listAlertFatigueCorrelationGroups({
        page: pageParam,
        pageSize: PAGE_SIZE,
      }),
    initialPageParam: 1,
    getNextPageParam: (last) =>
      last.page * last.page_size < last.total ? last.page + 1 : undefined,
  });

  const groups = useMemo<AlertFatigueCorrelationGroup[]>(
    () => q.data?.pages.flatMap((p) => p.groups) ?? [],
    [q.data],
  );
  const total = q.data?.pages[0]?.total;

  return (
    <div data-testid="alert-fatigue-correlation-groups">
      <Band title="Recent groups" count={total !== undefined ? `${total.toLocaleString()} total` : undefined} />
      {q.isError ? (
        <CardPad className="flex items-center justify-between gap-3 text-xs">
          <span className="text-sev-critical">
            {errorSentence(q.error, "Couldn't load groups.")}
          </span>
          <button className="btn" onClick={() => q.refetch()}>
            Retry
          </button>
        </CardPad>
      ) : q.isPending ? (
        <table className="ddt">
          <tbody>
            <SkRows rows={3} cols={1} />
          </tbody>
        </table>
      ) : groups.length === 0 ? (
        <EmptyState
          title="No alert groups"
          hint="Alerts of one service that arrive together appear here as one group."
        />
      ) : (
        <>
          <table className="ddt">
            <thead>
              <tr>
                <th className="!pl-4">Service</th>
                <th className="w-24">Severity</th>
                <th className="w-20 text-right">Alerts</th>
                <th className="w-40">Window</th>
                <th className="w-10" />
              </tr>
            </thead>
            <tbody>
              {groups.map((g) => (
                <CorrelationGroupRow key={g.id} group={g} />
              ))}
            </tbody>
          </table>
          {q.hasNextPage && (
            <div className="border-t border-ink-500/30 p-2 text-center">
              <button
                type="button"
                className="btn text-xs"
                disabled={q.isFetchingNextPage}
                onClick={() => q.fetchNextPage()}
              >
                {q.isFetchingNextPage ? "Loading…" : "Load more"}
              </button>
            </div>
          )}
        </>
      )}
    </div>
  );
}

function CorrelationGroupRow({ group }: { group: AlertFatigueCorrelationGroup }) {
  const [open, setOpen] = useState(false);
  const members = useQuery({
    queryKey: ["alert-fatigue-correlation-members", group.id],
    queryFn: () => api.listAlertFatigueCorrelationMembers(group.id),
    enabled: open,
    retry: false,
  });

  return (
    <>
      <tr>
        <td className="!pl-4 font-medium text-ink-100">
          {alertService(group.service)}
        </td>
        <td>
          <SeverityBadge severity={group.parent_severity} />
        </td>
        <td className="text-right tabular-nums text-ink-200">
          {group.member_count}
        </td>
        <td
          className="text-2xs text-ink-300"
          title={`${fmtAbs(group.window_start)} → ${fmtAbs(group.window_end)}`}
          data-testid={`alert-fatigue-group-window-${group.id}`}
        >
          {fmtWindowEnd(group.window_end)}
        </td>
        <td className="text-right">
          <button
            type="button"
            className="text-ink-300 hover:text-link"
            aria-expanded={open}
            aria-label={open ? "Hide the alerts" : "Show the alerts"}
            data-testid={`alert-fatigue-group-expand-${group.id}`}
            onClick={() => setOpen((v) => !v)}
          >
            {open ? (
              <ChevronDown size={14} aria-hidden />
            ) : (
              <ChevronRight size={14} aria-hidden />
            )}
          </button>
        </td>
      </tr>
      {open && (
        <tr>
          <td colSpan={5} className="bg-ink-950/30">
            {members.isPending ? (
              <div className="flex items-center gap-2 px-3 py-2 text-2xs text-ink-400">
                <Loader2 size={12} className="animate-spin" />
                Loading alerts…
              </div>
            ) : members.isError ? (
              <div className="px-3 py-2 text-2xs text-sev-critical">
                {errorSentence(members.error, "Couldn't load the alerts.")}
              </div>
            ) : members.data.members.length === 0 ? (
              <div className="px-3 py-2 text-2xs text-ink-400">
                No other alerts in this group.
              </div>
            ) : (
              <ul
                className="grid gap-1 px-3 py-2"
                data-testid={`alert-fatigue-group-members-${group.id}`}
              >
                {members.data.members.map((m) => (
                  <li
                    key={m.id}
                    className="flex items-center gap-2 text-2xs text-ink-300"
                  >
                    <SeverityBadge severity={m.child_severity} />
                    <span className="break-all font-mono text-ink-400">
                      {m.child_fingerprint}
                    </span>
                    <span
                      className="ml-auto shrink-0 text-ink-400"
                      title={fmtAbs(m.created_at)}
                    >
                      {fmtRel(m.created_at)}
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </td>
        </tr>
      )}
    </>
  );
}

// ---------------------------------------------------------------------------
// Dependencies (dependency-aware suppression)
// ---------------------------------------------------------------------------

function DependencySection() {
  const qc = useQueryClient();
  const toast = useToast();
  const { off, reviewing } = useFatigueState();
  const [msg, setMsg] = useState<string | null>(null);

  const dep = useQuery({
    queryKey: ["alert-fatigue-dependency"],
    queryFn: api.getAlertFatigueDependency,
    retry: false,
  });

  const save = useMutation({
    mutationFn: (body: {
      dependency_suppress_enabled?: boolean;
      dependency_lookback_seconds?: number;
    }) => api.setAlertFatigueDependency(body),
    onMutate: () => qc.cancelQueries({ queryKey: ["alert-fatigue-dependency"] }),
    onSuccess: (data) => {
      qc.setQueryData(["alert-fatigue-dependency"], data);
      setMsg(null);
      toast.push(savedToast("Dependencies saved", !off));
    },
    onError: (err: unknown) => {
      setMsg(saveError(err));
    },
  });

  const draft = useSecondsDraft(dep.data?.dependency_lookback_seconds ?? 0);
  const d = dep.isError ? undefined : dep.data;
  const busy = save.isPending;

  return (
    <SettingsCard
      testId="alert-fatigue-dependency"
      icon={<Network size={15} />}
      title="Dependencies"
      description="Hold downstream symptoms while an upstream cause is firing"
      meta={SAVES_ON_CHANGE}
      footer={
        d?.dependency_suppress_enabled && (
          <ApplyFooter
            draft={draft}
            saving={busy}
            applyTestId="alert-fatigue-dependency-lookback-apply"
            onApply={(seconds) =>
              save.mutate({ dependency_lookback_seconds: seconds })
            }
          />
        )
      }
    >
      {!d ? (
        <CardState loading={dep.isPending} error={dep.error} onRetry={() => dep.refetch()} what="dependency settings" />
      ) : (
        <>
          <FormRow
            label="Dependency suppression"
            htmlFor="alert-fatigue-dependency-switch"
            align="center"
            help={
              d.dependency_suppress_enabled && reviewing
                ? `No alerts are held back here while ${REVIEW_IS_ON} To hold alerts back, turn that off on the Alert fatigue page.`
                : "Never holds back the cause, anything more severe, or alerts that name a different AWS account, Region, cluster, or Alertmanager or Grafana server."
            }
          >
            <Switch
              button
              id="alert-fatigue-dependency-switch"
              checked={d.dependency_suppress_enabled}
              disabled={busy}
              testId="alert-fatigue-dependency-toggle"
              onChange={(on) => {
                draft.reset();
                save.mutate({ dependency_suppress_enabled: on });
              }}
            />
          </FormRow>
          {d.dependency_suppress_enabled && (
            <>
              <SecondsRow
                label="Open-incident lookback"
                help="How far back an open upstream incident counts"
                draft={draft}
                effective={d.effective_lookback_seconds}
                saving={busy}
                inputTestId="alert-fatigue-dependency-lookback"
              />
              <DependencyEdgeEditor />
            </>
          )}
          {msg && <ErrorLine text={msg} />}
        </>
      )}
    </SettingsCard>
  );
}

function DependencyEdgeEditor() {
  const qc = useQueryClient();
  const [downstream, setDownstream] = useState("");
  const [upstream, setUpstream] = useState("");
  const [msg, setMsg] = useState<string | null>(null);

  const q = useInfiniteQuery({
    queryKey: ["alert-fatigue-dependency-edges"],
    queryFn: ({ pageParam }) =>
      api.listAlertFatigueDependencyEdges({
        page: pageParam,
        pageSize: PAGE_SIZE,
      }),
    initialPageParam: 1,
    getNextPageParam: (last) =>
      last.page * last.page_size < last.total ? last.page + 1 : undefined,
  });

  const edges = useMemo<AlertFatigueDependencyEdge[]>(
    () => q.data?.pages.flatMap((p) => p.edges) ?? [],
    [q.data],
  );
  const total = q.data?.pages[0]?.total;
  const invalidate = () =>
    qc.invalidateQueries({ queryKey: ["alert-fatigue-dependency-edges"] });

  const add = useMutation({
    mutationFn: (body: { downstream: string; upstream: string }) =>
      api.addAlertFatigueDependencyEdge(body),
    onSuccess: () => {
      setDownstream("");
      setUpstream("");
      setMsg(null);
      invalidate();
    },
    onError: (err: unknown) =>
      setMsg(errorSentence(err, "Could not add the dependency")),
  });
  const remove = useMutation({
    mutationFn: (id: number) => api.removeAlertFatigueDependencyEdge(id),
    onSuccess: invalidate,
    onError: (err: unknown) =>
      setMsg(errorSentence(err, "Could not remove the dependency")),
  });

  const canAdd =
    downstream.trim() !== "" &&
    upstream.trim() !== "" &&
    downstream.trim().toLowerCase() !== upstream.trim().toLowerCase() &&
    !add.isPending;

  const submit = () => {
    if (!canAdd) return;
    add.mutate({ downstream: downstream.trim(), upstream: upstream.trim() });
  };

  return (
    <div data-testid="alert-fatigue-dependency-edges">
      <Band
        title="Dependency map"
        count={total !== undefined ? `${total.toLocaleString()} ${total === 1 ? "dependency" : "dependencies"}` : undefined}
      />

      <div className="flex flex-wrap items-end gap-3 border-t border-ink-500/30 px-4 py-3">
        <div>
          <label className="mb-1 block text-2xs text-ink-300" htmlFor="alert-fatigue-edge-downstream">
            Downstream
          </label>
          <input
            id="alert-fatigue-edge-downstream"
            data-testid="alert-fatigue-edge-downstream"
            className={`${SETTINGS_INPUT} w-40`}
            placeholder="e.g. checkout"
            value={downstream}
            disabled={add.isPending}
            onChange={(e) => setDownstream(e.target.value)}
          />
        </div>
        <span className="pb-2 text-2xs text-ink-400">depends on</span>
        <div>
          <label className="mb-1 block text-2xs text-ink-300" htmlFor="alert-fatigue-edge-upstream">
            Upstream
          </label>
          <input
            id="alert-fatigue-edge-upstream"
            data-testid="alert-fatigue-edge-upstream"
            className={`${SETTINGS_INPUT} w-40`}
            placeholder="e.g. postgres"
            value={upstream}
            disabled={add.isPending}
            onChange={(e) => setUpstream(e.target.value)}
          />
        </div>
        <button
          type="button"
          className="btn max-lg:h-10"
          data-testid="alert-fatigue-edge-add"
          disabled={!canAdd}
          onClick={submit}
        >
          <Plus size={12} aria-hidden />
          Add edge
        </button>
      </div>

      {msg && (
        <div className="px-4 py-2 text-2xs text-sev-critical" role="alert">
          {msg}
        </div>
      )}

      {q.isError ? (
        <CardPad className="flex items-center justify-between gap-3 text-xs">
          <span className="text-sev-critical">
            {errorSentence(q.error, "Couldn't load the dependencies.")}
          </span>
          <button className="btn" onClick={() => q.refetch()}>
            Retry
          </button>
        </CardPad>
      ) : q.isPending ? (
        <table className="ddt">
          <tbody>
            <SkRows rows={2} cols={1} />
          </tbody>
        </table>
      ) : edges.length === 0 ? (
        <EmptyState
          title="No dependencies yet"
          hint="Declare which services depend on which so their symptom pages are held behind the real cause."
        />
      ) : (
        <>
          <table className="ddt">
            <thead>
              <tr>
                <th className="!pl-4">Downstream</th>
                <th className="w-8" />
                <th>Upstream</th>
                <th className="w-32">Added</th>
                <th className="w-16 text-right" />
              </tr>
            </thead>
            <tbody>
              {edges.map((e) => (
                <tr key={e.id}>
                  <td className="!pl-4 font-medium text-ink-100">
                    {displayService(e.downstream)}
                  </td>
                  <td className="text-ink-400">
                    <ArrowRight size={14} aria-label="depends on" />
                  </td>
                  <td className="text-ink-200">{displayService(e.upstream)}</td>
                  <td className="text-2xs text-ink-300" title={fmtAbs(e.created_at)}>
                    {fmtRel(e.created_at)}
                  </td>
                  <td className="!pr-4 text-right">
                    <button
                      type="button"
                      className="btn px-2 py-1 text-2xs"
                      data-testid={`alert-fatigue-edge-remove-${e.id}`}
                      aria-label={`Remove edge ${e.downstream} depends on ${e.upstream}`}
                      disabled={remove.isPending}
                      onClick={() => remove.mutate(e.id)}
                    >
                      <Trash2 size={12} aria-hidden />
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {q.hasNextPage && (
            <div className="border-t border-ink-500/30 p-2 text-center">
              <button
                type="button"
                className="btn text-xs"
                disabled={q.isFetchingNextPage}
                onClick={() => q.fetchNextPage()}
              >
                {q.isFetchingNextPage ? "Loading…" : "Load more"}
              </button>
            </div>
          )}
        </>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Locked upsell
// ---------------------------------------------------------------------------

function LockedBody() {
  return (
    <EnterpriseLockedBody as="h4" title="Alert fatigue settings are an Enterprise capability">
      Choose which channel gets repeated (&ldquo;spam&rdquo;) alerts, group alerts of
      one service, and hold back alerts caused by a failing dependency. Available on Versus Enterprise.
    </EnterpriseLockedBody>
  );
}
