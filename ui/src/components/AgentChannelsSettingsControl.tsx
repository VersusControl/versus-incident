import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import {
  AlertCircle,
  Eye,
  EyeOff,
  Info,
  Loader2,
  MessageSquare,
  Send,
} from "lucide-react";
import {
  ApiError,
  api,
  type ChannelSettingsMap,
  type ChannelSettingsView,
} from "@/lib/api";
import {
  CHANNELS,
  CHANNEL_SCHEMA,
  buildChannelPut,
  channelLabel,
  fieldSetLabel,
  initialChannelValues,
  noEncryptionKeyMessage,
  passwordRequiredMessage,
  smtpPasswordNeeded,
  type ChannelName,
} from "@/lib/agentChannels";
import { ChannelIcon } from "@/components/ChannelIcon";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { CardPad, SettingsCard, SettingsFooter } from "@/components/settings/SettingsCard";
import { FormRow, SETTINGS_INPUT, Switch } from "@/components/settings/FormControls";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { adminGateState } from "@/lib/role";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

// AgentChannelsSettingsControl — the operator surface for the Enterprise
// runtime notification-channel config override (Item 2, the runtimeai sibling).
// It reads /enterprise/api/agent/channel-settings on mount. The six channels
// are presented TABBED — one segment per channel (icon + name), and only the
// active channel's data-driven form is shown (one field schema drives all six),
// each with an enable toggle, masked write-only secret inputs, and
// Save / Clear / Test.
//
// Like the AI-settings control, every request rides the SSO session cookie and
// is authorized by the caller's RBAC role (runtime:manage). The surface gates
// on useEffectiveRole:
//   not enterprise        → locked Enterprise upsell (no control)
//   no SSO session         → "sign in to manage" notice
//   viewer / responder     → read-only "requires the admin role" notice
//   admin / owner          → the live channel controls
//   422 no_encryption_key  → server master key not set (actionable, admin only)
//
// A secret is NEVER persisted to browser storage. It lives transiently in React
// state, is sent on the single PUT (blank preserves the stored one), then
// cleared. The server never returns a secret — only a masked hint.

// PROXY_FIELD is the one field pulled out of the per-channel field grid onto its
// own line: it is not a value but a switch that routes the channel through the
// server's shared proxy. When ON it REVEALS what "proxy" means (see
// ProxyReference). The runtime channel store carries only this boolean
// (runtimechannels kindBool) pointing at the deployment-level `proxy:` config —
// there are NO per-channel runtime proxy fields — so the reveal is a read-only
// reference to that global config, not editable fields.
const PROXY_FIELD = "use_proxy";

export function AgentChannelsSettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const access = useEffectiveRole();
  // The panel is TABBED — one segment per channel, only the active channel's
  // form is shown (never all six stacked). The active tab is local UI state.
  const [activeChannel, setActiveChannel] = useState<ChannelName>(CHANNELS[0]);
  const gate = adminGateState({
    loading: access.loading,
    enterprise: access.enterprise,
    hasSession: access.hasSession,
    isAdmin: access.isAdmin,
  });

  const settings = useQuery<ChannelSettingsMap>({
    queryKey: ["agent-channel-settings"],
    queryFn: api.getChannelSettings,
    enabled: gate === "admin",
    retry: (count, err) => {
      if (err instanceof ApiError && [401, 403, 404, 503].includes(err.status)) {
        return false;
      }
      return count < 1;
    },
  });

  const status = settings.error instanceof ApiError ? settings.error.status : null;

  if (gate === "loading") {
    return (
      <ChannelsShell>
        <CardPad>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Checking access…
          </div>
        </CardPad>
      </ChannelsShell>
    );
  }
  if (gate === "locked") {
    return <ChannelsShell muted><CardPad><LockedBody /></CardPad></ChannelsShell>;
  }
  if (gate === "sign-in") {
    return <ChannelsShell><CardPad><AdminAccessNotice reason="sign-in" /></CardPad></ChannelsShell>;
  }
  if (gate === "read-only") {
    return <ChannelsShell><CardPad><AdminAccessNotice reason="role" /></CardPad></ChannelsShell>;
  }
  if (status === 403 || status === 404) {
    return <ChannelsShell muted><CardPad><LockedBody /></CardPad></ChannelsShell>;
  }
  if (settings.isPending) {
    return (
      <ChannelsShell>
        <CardPad>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Reading channel settings…
          </div>
        </CardPad>
      </ChannelsShell>
    );
  }
  if (settings.isError || !settings.data) {
    return (
      <ChannelsShell>
        <CardPad className="flex items-center justify-between gap-3 text-xs">
          <span className="flex items-center gap-1.5 text-sev-critical">
            <AlertCircle size={13} />
            {errorSentence(settings.error, "Couldn't read channel settings.")}
          </span>
          <button className="btn" onClick={() => settings.refetch()}>
            Retry
          </button>
        </CardPad>
      </ChannelsShell>
    );
  }

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ["agent-channel-settings"] });
    // Enabling/disabling a channel changes capabilities.report.channels, which
    // drives the incident-report channel picker (and report-action gating).
    // Invalidate it so the picker refreshes without a hard reload.
    qc.invalidateQueries({ queryKey: ["capabilities"] });
  };

  return (
    <>
      <div
        role="tablist"
        aria-label="Notification channel"
        className="flex flex-wrap gap-1 border-b border-ink-500/40"
      >
        {CHANNELS.map((channel) => {
          const active = channel === activeChannel;
          const isOverride = settings.data[channel]?.source === "override";
          return (
            <button
              key={channel}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => setActiveChannel(channel)}
              className={clsx(
                "-mb-px inline-flex items-center gap-1.5 border-b-2 px-3 py-2 text-xs font-medium",
                active
                  ? "border-accent-bright text-ink-50"
                  : "border-transparent text-ink-300 hover:text-ink-100",
              )}
            >
              {channelLabel(channel)}
              {isOverride && (
                <span
                  className="size-1.5 rounded-full bg-link"
                  aria-label="has settings saved here"
                />
              )}
            </button>
          );
        })}
      </div>
      <ChannelCard
        key={activeChannel}
        channel={activeChannel}
        view={settings.data[activeChannel]}
        refetch={() => settings.refetch()}
        invalidate={invalidate}
        toast={toast}
      />
    </>
  );
}

// ChannelCard — one channel's data-driven form. Local form state lives here so
// each card manages its own enable/field values (no conditional hooks).
function ChannelCard({
  channel,
  view,
  refetch,
  invalidate,
  toast,
}: {
  channel: string;
  view: ChannelSettingsView | undefined;
  refetch: () => void;
  invalidate: () => void;
  toast: ReturnType<typeof useToast>;
}) {
  const schema = CHANNEL_SCHEMA[channel] ?? [];
  const [enabled, setEnabled] = useState<boolean>(view?.enabled ?? false);
  const [values, setValues] = useState<Record<string, string>>(() =>
    initialChannelValues(channel, view),
  );
  const [showSecret, setShowSecret] = useState<Record<string, boolean>>({});

  useEffect(() => {
    setEnabled(view?.enabled ?? false);
    setValues(initialChannelValues(channel, view));
    setShowSecret({});
  }, [channel, view]);

  const save = useMutation({
    mutationFn: () =>
      api.setChannelSettings(channel, buildChannelPut(channel, enabled, values)),
    onSuccess: () => {
      toast.push({ title: `${channelLabel(channel)} saved`, tone: "ok" });
      // Drop the transient secrets the moment the PUT lands.
      setValues((v) => {
        const next = { ...v };
        for (const f of schema) if (f.secret) next[f.name] = "";
        return next;
      });
      setShowSecret({});
      invalidate();
      refetch();
    },
    onError: (err) => {
      if (noEncryptionKeyMessage(err)) {
        setValues((v) => {
          const next = { ...v };
          for (const f of schema) if (f.secret) next[f.name] = "";
          return next;
        });
        return; // surfaced inline below
      }
      if (passwordRequiredMessage(err)) return; // shown at the password field
      toast.push({
        title: `Couldn't save ${channelLabel(channel)}`,
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const clear = useMutation({
    mutationFn: () => api.clearChannelSettings(channel),
    onSuccess: () => {
      toast.push({ title: `${channelLabel(channel)} reverted to default`, tone: "ok" });
      invalidate();
      refetch();
    },
    onError: (err) => {
      toast.push({
        title: `Couldn't revert ${channelLabel(channel)}`,
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const test = useMutation({
    mutationFn: () => api.testChannel(channel),
    onSuccess: () => toast.push({ title: `${channelLabel(channel)} test sent`, tone: "ok" }),
    onError: (err) =>
      toast.push({
        title: `${channelLabel(channel)} test failed`,
        description: errorSentence(err),
        tone: "error",
      }),
  });

  const busy = save.isPending || clear.isPending || test.isPending;
  const onOverride = view?.source === "override";
  const noKeyMsg = noEncryptionKeyMessage(save.error);
  const mailServerChanged = smtpPasswordNeeded(channel, view, values);
  const passwordError = values.password?.trim() ? null : passwordRequiredMessage(save.error) ?? mailServerChanged;

  // "Use proxy" is rendered on its OWN line below the field grid (not inline),
  // and REVEALS the proxy reference when checked. gridFields is every other
  // field; proxyField is the toggle when this channel supports it.
  const proxyField = schema.find((f) => f.name === PROXY_FIELD);
  const gridFields = schema.filter((f) => f.name !== PROXY_FIELD);
  const proxyOn = values[PROXY_FIELD] === "true";

  return (
    <SettingsCard
      testId={`channel-card-${channel}`}
      icon={<ChannelIcon id={channel} size={15} />}
      title={channelLabel(channel)}
      meta={
        <>
          <span
            data-testid={`channel-enable-state-${channel}`}
            className={`pill ${enabled ? "pill-good" : ""}`}
          >
            {enabled ? "Enabled" : "Disabled"}
          </span>
          <ProvenanceChip source={view?.source ?? "yaml"} />
        </>
      }
      footer={
        <SettingsFooter hint="Changes take effect on the next alert">
          {onOverride && (
            <>
              <button
                type="button"
                disabled={busy}
                onClick={() => clear.mutate()}
                className="btn max-lg:h-10"
                title="Remove the settings saved here and use the config file"
              >
                Clear override
              </button>
              <button
                type="button"
                disabled={busy}
                onClick={() => test.mutate()}
                className="btn max-lg:h-10"
                title="Send a test alert to this channel"
              >
                <Send size={13} aria-hidden />
                Test
              </button>
            </>
          )}
          <button
            type="button"
            disabled={busy || mailServerChanged !== null}
            onClick={() => save.mutate()}
            className="btn btn-primary max-lg:h-10"
          >
            {save.isPending ? "Saving…" : "Save"}
          </button>
        </SettingsFooter>
      }
    >
      <FormRow
        label="Enable this channel"
        htmlFor={`channel-enable-${channel}`}
        align="center"
        help="Off keeps it configured but unused"
        testId={`channel-enable-control-${channel}`}
      >
        <Switch
          button
          id={`channel-enable-${channel}`}
          checked={enabled}
          disabled={busy}
          testId={`channel-enable-toggle-${channel}`}
          onChange={setEnabled}
        />
      </FormRow>

      {gridFields.map((f) => {
        const mf = view?.fields?.[f.name];
        const error = f.name === "password" ? passwordError : null;
        const errorId = `${channel}-${f.name}-error`;
        if (f.bool) {
          return (
            <FormRow key={f.name} label={f.label} htmlFor={`${channel}-${f.name}`} align="center">
              <Switch
                id={`${channel}-${f.name}`}
                checked={values[f.name] === "true"}
                disabled={busy}
                onChange={(on) => setValues((v) => ({ ...v, [f.name]: on ? "true" : "false" }))}
              />
            </FormRow>
          );
        }
        return (
          <FormRow
            key={f.name}
            label={f.label}
            htmlFor={`${channel}-${f.name}`}
            error={error ?? undefined}
            errorId={errorId}
            help={f.secret && !error ? `${fieldSetLabel(mf?.set ?? false, mf?.hint ?? "")}, blank keeps it` : undefined}
          >
            <div className="relative max-w-md">
              <input
                id={`${channel}-${f.name}`}
                type={f.secret && !showSecret[f.name] ? "password" : "text"}
                autoComplete="off"
                aria-invalid={error ? true : undefined}
                aria-describedby={error ? errorId : undefined}
                placeholder={f.secret && mf?.set && !error ? "•••• stored" : ""}
                value={values[f.name] ?? ""}
                disabled={busy}
                onChange={(e) =>
                  setValues((v) => ({ ...v, [f.name]: e.target.value }))
                }
                className={clsx(SETTINGS_INPUT, f.secret && "pr-9")}
              />
              {f.secret && (
                <button
                  type="button"
                  aria-label={showSecret[f.name] ? "Hide value" : "Show value"}
                  aria-pressed={!!showSecret[f.name]}
                  className="absolute right-1 top-1/2 -translate-y-1/2 rounded-control p-1.5 text-ink-300 hover:bg-ink-600 hover:text-ink-100"
                  onClick={() =>
                    setShowSecret((s) => ({ ...s, [f.name]: !s[f.name] }))
                  }
                >
                  {showSecret[f.name] ? (
                    <EyeOff size={13} aria-hidden />
                  ) : (
                    <Eye size={13} aria-hidden />
                  )}
                </button>
              )}
            </div>
          </FormRow>
        );
      })}

      {/* Use proxy — its own row after the fields. When on it reveals the
          proxy reference. */}
      {proxyField && (
        <FormRow label={proxyField.label} htmlFor={`${channel}-${PROXY_FIELD}`} align="center">
          <Switch
            id={`${channel}-${PROXY_FIELD}`}
            checked={proxyOn}
            disabled={busy}
            onChange={(on) => setValues((v) => ({ ...v, [PROXY_FIELD]: on ? "true" : "false" }))}
          />
        </FormRow>
      )}
      {proxyOn && <ProxyReference />}

      {noKeyMsg && (
        <CardPad>
          <div
            role="alert"
            className="flex items-start gap-2 rounded-control border border-sev-warn/40 bg-sev-warn/10 p-2.5 text-xs"
          >
            <AlertCircle size={13} className="mt-0.5 shrink-0 text-sev-warning-text" aria-hidden />
            <p className="text-ink-200">{noKeyMsg}</p>
          </div>
        </CardPad>
      )}
    </SettingsCard>
  );
}

// ProxyReference is the read-only reveal shown when a channel's "Use proxy" is
// on. The runtime channel store carries only the use_proxy BOOLEAN — it points
// at the deployment-level `proxy:` config (URL / username / password), shared by
// every channel that turns proxy on and set at deploy time. So this reveals
// WHERE the proxy settings live and that they are not editable at runtime,
// rather than fabricating per-channel proxy fields the runtime store lacks.
// (Making per-channel proxy fields editable at runtime would require adding them
// to the enterprise runtimechannels field schema.)
function ProxyReference() {
  return (
    <CardPad>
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
    </CardPad>
  );
}

// ProvenanceChip — override vs default, never color alone.
function ProvenanceChip({ source }: { source: "override" | "yaml" }) {
  const override = source === "override";
  return (
    <span
      className={clsx("pill", override && "pill-accent")}
    >
      {override ? "Saved here" : "From config file"}
    </span>
  );
}

// ChannelsShell — the surface every state renders inside; the section heading
// comes from the Admin settings layout.
function ChannelsShell({ children, muted }: { children: React.ReactNode; muted?: boolean }) {
  return (
    <SettingsCard icon={<MessageSquare size={15} />} title="Channels" muted={muted}>
      {children}
    </SettingsCard>
  );
}

// LockedBody — the shared Enterprise-only locked upsell, channels copy.
function LockedBody() {
  return (
    <EnterpriseLockedBody as="h4" title="Changing channels here is an Enterprise capability">
      Configure notification channels — rotate a Slack/Telegram/Teams/Lark/Viber
      credential or SMTP login and turn a channel on or off — here, without a restart. Available on Versus
      Enterprise.
    </EnterpriseLockedBody>
  );
}
