import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import {
  AlertCircle,
  Cpu,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  RotateCcw,
  Sparkles,
} from "lucide-react";
import { ApiError, api, AI_PROVIDERS, type AISettingsView } from "@/lib/api";
import {
  effectiveAITransportLabel,
  buildAISettingsSave,
  keyRequiredMessage,
  keySetLabel,
  noEncryptionKeyMessage,
  projectAISettingsProvider,
  usesConfigFileAI,
} from "@/lib/agentAI";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { CardPad, SaveButton, SettingsCard, SettingsFooter } from "@/components/settings/SettingsCard";
import { FormRow, SETTINGS_INPUT, Switch } from "@/components/settings/FormControls";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { adminGateState } from "@/lib/role";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

// AgentAISettingsControl — the operator surface for the Enterprise runtime
// AI-settings override. It reads /enterprise/api/agent/ai-settings on
// mount, shows the EFFECTIVE enable (override or YAML floor), whether a key is
// set (masked — last4 only, NEVER the key), and lets an admin choose a provider
// or custom OpenAI-compatible endpoint.
//
// Like the mode control, every request rides the SSO session cookie and is
// authorized by the caller's RBAC role (runtime:manage) — NOT a static admin
// token. The surface is gated on the caller's effective role (useEffectiveRole):
//   not enterprise        → locked Enterprise upsell (no control)
//   no SSO session         → "sign in to manage" notice
//   viewer / responder     → read-only "requires the admin role" notice
//   admin / owner          → the live AI-settings control
//   422 no_encryption_key  → server master key not set (actionable, admin only)
//
// The AI key is NEVER persisted to localStorage/sessionStorage. It lives in a
// transient React state field, is sent on the single PUT, then cleared. The
// server never returns it.

export function AgentAISettingsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const access = useEffectiveRole();
  const gate = adminGateState({
    loading: access.loading,
    enterprise: access.enterprise,
    hasSession: access.hasSession,
    isAdmin: access.isAdmin,
  });

  const settings = useQuery<AISettingsView>({
    queryKey: ["agent-ai-settings"],
    queryFn: api.getAISettings,
    // Only an admin issues the privileged GET (fail closed for viewers).
    enabled: gate === "admin",
    retry: (count, err) => {
      if (
        err instanceof ApiError &&
        [401, 403, 404, 503].includes(err.status)
      ) {
        return false;
      }
      return count < 1;
    },
  });

  const status = settings.error instanceof ApiError ? settings.error.status : null;

  // ----- role gate (SSO session + RBAC role) ----------
  if (gate === "loading") {
    return (
      <AIShell>
        <AINote>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Checking access…
          </div>
        </AINote>
      </AIShell>
    );
  }
  if (gate === "locked") {
    return <WithoutLicense />;
  }
  if (gate === "sign-in") {
    return <AIShell><AINote><AdminAccessNotice reason="sign-in" /></AINote></AIShell>;
  }
  if (gate === "read-only") {
    return <AIShell><AINote><AdminAccessNotice reason="role" /></AINote></AIShell>;
  }

  // ----- locked / upsell (defensive: admin whose binary lost the route) -----
  if (status === 403 || status === 404) {
    return <AIShell muted><AINote><LockedBody /></AINote></AIShell>;
  }

  // ----- loading ------------------------------------------------------------
  if (settings.isPending) {
    return (
      <AIShell>
        <AINote>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Reading AI settings…
          </div>
        </AINote>
      </AIShell>
    );
  }

  // ----- other errors -------------------------------------------------------
  if (settings.isError || !settings.data) {
    return (
      <AIShell>
        <AINote>
        <div className="flex items-center justify-between gap-3 text-xs">
          <span className="flex items-center gap-1.5 text-sev-critical">
            <AlertCircle size={13} />
            {errorSentence(settings.error, "The saved AI settings could not be read. Check the Versus server log, then retry.")}
          </span>
          <button className="btn" onClick={() => settings.refetch()}>
            Retry
          </button>
        </div>
        </AINote>
      </AIShell>
    );
  }

  return (
      <SettingsBody
        view={settings.data}
        refetch={() => settings.refetch()}
        invalidate={() => {
          // Re-read authoritative state and keep the runtime banner's AI chip
          // (sourced from agent-config) in sync, mirroring the mode control.
          qc.invalidateQueries({ queryKey: ["agent-ai-settings"] });
          qc.invalidateQueries({ queryKey: ["agent-config"] });
        }}
        toast={toast}
      />
  );
}

// WithoutLicense: the config file decides, except that an admin's "off" from
// before the license ended still holds. Only then is there a button here; while
// AI is off for another reason, the card says which one and what to do.
function WithoutLicense() {
  const qc = useQueryClient();
  const toast = useToast();
  const config = useQuery({ queryKey: ["agent-config"], queryFn: api.getAgentConfig, retry: false });
  const turnOn = useMutation({
    mutationFn: () => api.setAISettings(true),
    onSuccess: (saved) => {
      // While AI stays off, the card shows the reason the server now gives.
      if (saved.enabled) toast.push({ title: "AI is on", tone: "ok" });
      return qc.invalidateQueries({ queryKey: ["agent-config"] });
    },
    onError: (err) => toast.push({ title: "Couldn't turn on AI", description: errorSentence(err), tone: "error" }),
  });
  const ai = config.data?.ai;
  const stillOff = turnOn.data?.enabled === false;
  if (!ai || ai.enable || !(ai.can_turn_on || ai.how_to_turn_on || stillOff)) return <AIShell muted><AINote><LockedBody /></AINote></AIShell>;
  // This is the page that sentence sends people to.
  const reason = ai.how_to_turn_on?.replace(/\s*Turn it on in Admin > AI provider\.$/, "") || "AI is off.";
  return (
    <AIShell meta={<span className="pill">Disabled</span>}>
      <AINote>
        <div className="flex flex-wrap items-center justify-between gap-3 text-xs text-ink-300">
          <p role={stillOff ? "alert" : undefined}>
            {stillOff && "AI is still off. "}{reason}{ai.can_turn_on && " Turning it on uses the provider and key in the config file."}
          </p>
          {ai.can_turn_on && (
            <button type="button" className="btn" disabled={turnOn.isPending} onClick={() => turnOn.mutate()}>
              {turnOn.isPending ? <Loader2 size={13} className="animate-spin" aria-hidden /> : <Sparkles size={13} aria-hidden />} Turn on AI
            </button>
          )}
        </div>
      </AINote>
      {!ai.can_turn_on && <AINote><LockedBody /></AINote>}
    </AIShell>
  );
}

// SettingsBody — the populated control. Split out so the local enable/key form
// state lives below the data-loading guards (no conditional hooks).
function SettingsBody({
  view,
  refetch,
  invalidate,
  toast,
}: {
  view: AISettingsView;
  refetch: () => void;
  invalidate: () => void;
  toast: ReturnType<typeof useToast>;
}) {
  // Local enable mirrors the effective enable from GET; it re-syncs whenever a
  // fresh authoritative view arrives. The key field is transient (in-memory
  // only) and never seeded from the (masked) server view.
  // With a key problem AI was turned on and only its key fails, so the switch
  // shows on and a save with a new key turns AI on again.
  const keyProblem = Boolean(view.problem) && view.problem !== "damaged";
  const [enabled, setEnabled] = useState(view.enabled || keyProblem);
  const [provider, setProvider] = useState(projectAISettingsProvider(view));
  const [baseURL, setBaseURL] = useState(view.base_url ?? "");
  const [keyInput, setKeyInput] = useState("");
  const [showKey, setShowKey] = useState(false);
  const [confirmClear, setConfirmClear] = useState(false);

  useEffect(() => {
    setEnabled(view.enabled || keyProblem);
    setProvider(projectAISettingsProvider({
      provider: view.provider,
      base_url: view.base_url,
      yaml_provider: view.yaml_provider,
    }));
    setBaseURL(view.base_url ?? "");
  }, [
    view.enabled,
    keyProblem,
    view.source,
    view.key_set,
    view.last4,
    view.provider,
    view.base_url,
    view.base_url_inherited,
    view.yaml_provider,
  ]);

  const save = useMutation({
    mutationFn: (vars: {
      enabled: boolean;
      provider: string;
      apiKey: string;
      baseURL?: string;
    }) => api.setAISettings(vars.enabled, vars.provider, vars.apiKey, vars.baseURL),
    onSuccess: (saved, sent) => {
      toast.push(sent.enabled && !saved.enabled
        ? { title: "Settings saved, but AI is still off", description: saved.problem_text || undefined, tone: "error" }
        : { title: "AI settings saved", tone: "ok" });
      if (sent.baseURL === undefined) {
        // Only the switch was sent: show the provider and address still in use.
        setProvider(projectAISettingsProvider(saved));
        setBaseURL(saved.base_url ?? "");
      }
      setKeyInput(""); // drop the transient key the moment the PUT lands
      setShowKey(false);
      invalidate();
      refetch();
    },
    onError: (err) => {
      // The no_encryption_key denial (422) is surfaced inline as an actionable
      // server-config message, not a generic toast.
      if (noEncryptionKeyMessage(err)) {
        setKeyInput(""); // never keep a key we couldn't store
        return;
      }
      if (keyRequiredMessage(err)) return; // shown at the key field
      toast.push({
        title: "Couldn't save AI settings",
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const clear = useMutation({
    mutationFn: () => api.clearAISettings(),
    onSuccess: () => {
      toast.push({ title: "Back to the settings from the config file", tone: "ok" });
      setConfirmClear(false);
      setKeyInput("");
      setShowKey(false);
      invalidate();
      refetch();
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't revert AI settings",
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const busy = save.isPending || clear.isPending;
  const onOverride = view.source === "override";
  const noKeyMsg = noEncryptionKeyMessage(save.error);
  const keyError = keyInput.trim() ? null : keyRequiredMessage(save.error) ?? (keyProblem && view.problem_text ? view.problem_text : null);
  const fromFile = usesConfigFileAI(view);
  const {
    input,
    providerNotice,
    endpointNotice,
    requireKey,
    customEndpointMissing,
    keepsRest,
  } = buildAISettingsSave(
    view,
    enabled,
    provider,
    keyInput,
    baseURL,
  );

  const edited = provider !== projectAISettingsProvider(view) || baseURL.trim() !== (view.base_url ?? "").trim() || keyInput.trim() !== "";

  const onSave = () => {
    if (requireKey || customEndpointMissing) return;
    save.mutate(input);
  };

  const keyHelp = requireKey
    ? `Required for ${provider}`
    : provider === "ollama"
      ? view.key_set || keyInput.trim() ? "Cleared when saved" : undefined
      : view.key_set && !keyProblem && !providerNotice.show && !endpointNotice.show
        ? "Leave blank to keep the current key"
        : fromFile && input.baseURL === undefined && !keepsRest && provider !== "ollama"
          ? "Leave blank to use the AI in the config file"
          : undefined;

  return (
    <>
      <AIShell
        meta={
          <>
            <span className={`pill ${view.enabled ? "pill-good" : ""}`}>
              {view.enabled ? "Enabled" : "Disabled"}
            </span>
            <span className="inline-flex items-center gap-1.5 text-2xs text-ink-300">
              <KeyRound size={12} aria-hidden className="text-ink-400" />
              {fromFile ? "From the config file" : keySetLabel(view.key_set, view.last4)}
            </span>
          </>
        }
        footer={
          <SettingsFooter hint="Detect works with or without AI">
            <SaveButton
              saving={save.isPending}
              disabled={busy || requireKey || customEndpointMissing}
              onClick={onSave}
            />
          </SettingsFooter>
        }
      >
        {view.problem && !(keyProblem && view.problem_text) && (
          <CardPad>
            <Notice warn message="The saved AI settings can't be used, so AI is off. Enter them again and save to repair them." />
          </CardPad>
        )}
        <FormRow label="Enable AI" htmlFor="ai-enabled" align="center" help="When off, Versus sends nothing to the AI provider, including for chat and runbook search.">
          <Switch id="ai-enabled" checked={enabled} disabled={busy} onChange={setEnabled} />
        </FormRow>

        <FormRow
          label="Provider"
          htmlFor="ai-provider"
          help={
            <>
              Custom calls an OpenAI-compatible URL
              <span className="mt-0.5 flex items-center gap-1.5">
                <Cpu size={12} aria-hidden />
                Connects with: {effectiveAITransportLabel(view.base_url, view.provider || view.yaml_provider)}
              </span>
            </>
          }
        >
          <select
            id="ai-provider"
            value={provider}
            disabled={busy}
            onChange={(e) => setProvider(e.target.value)}
            className={`${SETTINGS_INPUT} max-w-xs`}
          >
            {AI_PROVIDERS.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
            <option value="custom">Custom</option>
          </select>
          {keepsRest && edited && (
            <Notice warn={false} message="With AI off, saving keeps the current provider and key." />
          )}
          {providerNotice.show && (
            <Notice warn={providerNotice.tone === "warn"} message={providerNotice.message} />
          )}
          {endpointNotice.show && (
            <Notice warn={endpointNotice.requireKey} message={endpointNotice.message} />
          )}
        </FormRow>

        {provider === "custom" && (
          <FormRow label="OpenAI-compatible base URL" htmlFor="ai-base-url" help="Used only when the provider is Custom">
            <input
              id="ai-base-url"
              type="url"
              autoComplete="url"
              placeholder="https://api.example.com/v1"
              value={baseURL}
              disabled={busy}
              onChange={(e) => setBaseURL(e.target.value)}
              className={`${SETTINGS_INPUT} max-w-lg`}
            />
          </FormRow>
        )}

        {/* Masked API key (transient — never persisted to browser storage) */}
        <FormRow label="API key" htmlFor="ai-api-key" help={keyHelp} error={keyError ?? undefined} errorId="ai-api-key-error">
          <div className="relative max-w-md">
            <input
              id="ai-api-key"
              type={showKey ? "text" : "password"}
              autoComplete="off"
              aria-invalid={keyError ? true : undefined}
              aria-describedby={keyError ? "ai-api-key-error" : undefined}
              placeholder={view.key_set ? "•••• stored" : "sk-…"}
              value={keyInput}
              disabled={busy}
              onChange={(e) => setKeyInput(e.target.value)}
              className={`${SETTINGS_INPUT} pr-9`}
            />
            <button
              type="button"
              aria-label={showKey ? "Hide key" : "Show key"}
              aria-pressed={showKey}
              className="absolute right-1 top-1/2 -translate-y-1/2 rounded-control p-1.5 text-ink-300 hover:bg-ink-600 hover:text-ink-100"
              onClick={() => setShowKey((s) => !s)}
            >
              {showKey ? <EyeOff size={13} aria-hidden /> : <Eye size={13} aria-hidden />}
            </button>
          </div>
        </FormRow>

        {/* no_encryption_key (422) — actionable server-config message */}
        {noKeyMsg && (
          <CardPad>
            <div
              role="alert"
              className="flex items-start gap-2 rounded-control border border-sev-warn/40 bg-sev-warn/10 p-3 text-xs"
            >
              <AlertCircle size={14} className="mt-0.5 shrink-0 text-sev-warning-text" aria-hidden />
              <div>
                <p className="font-medium text-ink-100">Server can't store the API key</p>
                <p className="mt-0.5 text-ink-300">{noKeyMsg}</p>
              </div>
            </div>
          </CardPad>
        )}
      </AIShell>

      {onOverride && (
        <SettingsCard
          tone="danger"
          icon={<RotateCcw size={15} />}
          title="Saved settings"
          description="The settings above replace the ones in the config file"
        >
          <FormRow
            label="Use the config file settings"
            align="center"
            help="Removes the settings saved here, including the API key"
          >
            <button
              type="button"
              disabled={busy}
              onClick={() => setConfirmClear(true)}
              className="btn btn-danger max-lg:h-10"
            >
                Use config file
              </button>
          </FormRow>
        </SettingsCard>
      )}

      {confirmClear && (
        <ConfirmDialog
          title="Use the AI settings from the config file?"
          tone="danger"
          confirmLabel="Use config file"
          busy={clear.isPending}
          error={clear.error instanceof Error ? clear.error : null}
          onClose={() => {
            if (!clear.isPending) setConfirmClear(false);
          }}
          onConfirm={() => clear.mutate()}
          message="The API key saved here is deleted, and the agent uses the AI settings from the config file."
        />
      )}
    </>
  );
}

// Notice is an inline provider or endpoint note under the Provider select.
function Notice({ warn, message }: { warn: boolean; message: string }) {
  return (
    <div
      role={warn ? "alert" : undefined}
      className={clsx(
        "mt-2 flex max-w-lg items-start gap-2 rounded-control border p-2.5 text-2xs",
        warn ? "border-sev-warn/40 bg-sev-warn/10" : "border-link/30 bg-link/10",
      )}
    >
      <AlertCircle
        size={13}
        aria-hidden
        className={clsx("mt-0.5 shrink-0", warn ? "text-sev-warning-text" : "text-link")}
      />
      <p className="text-ink-200">{message}</p>
    </div>
  );
}

// AIShell — the Provider card every state renders inside; the section
// heading comes from the Admin settings layout.
function AIShell({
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
      icon={<Sparkles size={15} />}
      title="Provider"
      description="Turns AI on and sets the model provider it calls"
      meta={meta}
      footer={footer}
      muted={muted}
    >
      {children}
    </SettingsCard>
  );
}

// AINote holds a state (checking, an error, an access notice) inside the card.
function AINote({ children }: { children: React.ReactNode }) {
  return <CardPad>{children}</CardPad>;
}

// LockedBody — the shared Enterprise-only locked upsell, with AI-settings copy.
function LockedBody() {
  return (
    <EnterpriseLockedBody as="h4" title="AI settings are an Enterprise capability">
      Manage the agent's AI provider key and turn AI on or off here, without a restart. Available on Versus Enterprise.
    </EnterpriseLockedBody>
  );
}
