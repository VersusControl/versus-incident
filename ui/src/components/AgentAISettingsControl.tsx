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
  keySetLabel,
  noEncryptionKeyMessage,
  projectAISettingsProvider,
} from "@/lib/agentAI";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { CardPad, SaveButton, SettingsCard, SettingsFooter } from "@/components/settings/SettingsCard";
import { FormRow, SETTINGS_INPUT, Switch } from "@/components/settings/FormControls";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { adminGateState } from "@/lib/role";
import { useToast } from "@/components/toastContext";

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
    return <AIShell muted><AINote><LockedBody /></AINote></AIShell>;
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
            {settings.error instanceof Error
              ? settings.error.message
              : "Couldn't read AI settings."}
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
  const [enabled, setEnabled] = useState(view.enabled);
  const [provider, setProvider] = useState(projectAISettingsProvider(view));
  const [baseURL, setBaseURL] = useState(view.base_url ?? "");
  const [keyInput, setKeyInput] = useState("");
  const [showKey, setShowKey] = useState(false);
  const [confirmClear, setConfirmClear] = useState(false);

  useEffect(() => {
    setEnabled(view.enabled);
    setProvider(projectAISettingsProvider({
      provider: view.provider,
      base_url: view.base_url,
    }));
    setBaseURL(view.base_url ?? "");
  }, [
    view.enabled,
    view.source,
    view.key_set,
    view.last4,
    view.provider,
    view.base_url,
    view.base_url_inherited,
  ]);

  const save = useMutation({
    mutationFn: (vars: {
      enabled: boolean;
      provider: string;
      apiKey: string;
      baseURL: string;
    }) => api.setAISettings(vars.enabled, vars.provider, vars.apiKey, vars.baseURL),
    onSuccess: () => {
      toast.push({ title: "AI settings saved", tone: "ok" });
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
      toast.push({
        title: "Couldn't save AI settings",
        description: err instanceof Error ? err.message : String(err),
        tone: "error",
      });
    },
  });

  const clear = useMutation({
    mutationFn: () => api.clearAISettings(),
    onSuccess: () => {
      toast.push({ title: "Reverted to YAML floor", tone: "ok" });
      setConfirmClear(false);
      setKeyInput("");
      setShowKey(false);
      invalidate();
      refetch();
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't revert AI settings",
        description: err instanceof Error ? err.message : String(err),
        tone: "error",
      });
    },
  });

  const busy = save.isPending || clear.isPending;
  const onOverride = view.source === "override";
  const noKeyMsg = noEncryptionKeyMessage(save.error);
  const {
    input,
    providerNotice,
    endpointNotice,
    requireKey,
    customEndpointMissing,
  } = buildAISettingsSave(
    view,
    enabled,
    provider,
    keyInput,
    baseURL,
  );

  const onSave = () => {
    if (requireKey || customEndpointMissing) return;
    save.mutate(input);
  };

  const keyHelp = requireKey
    ? `Required for ${provider}`
    : provider === "ollama"
      ? "Cleared when saved"
      : "Leave blank to keep the current key";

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
              {keySetLabel(view.key_set, view.last4)}
            </span>
          </>
        }
        footer={
          <SettingsFooter hint="Detect mode requires AI">
            <SaveButton
              saving={save.isPending}
              disabled={busy || requireKey || customEndpointMissing}
              onClick={onSave}
            />
          </SettingsFooter>
        }
      >
        <FormRow label="Enable AI for this org" htmlFor="ai-enabled" align="center" help="Turns AI calls on for the agent">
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
                Effective transport: {effectiveAITransportLabel(view.base_url, view.provider)}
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
        <FormRow label="API key" htmlFor="ai-api-key" help={keyHelp}>
          <div className="relative max-w-md">
            <input
              id="ai-api-key"
              type={showKey ? "text" : "password"}
              autoComplete="off"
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
          title="Runtime override"
          description="The settings above override the YAML configuration"
        >
          <FormRow
            label="Clear runtime override"
            align="center"
            help="Reverts enable, provider, endpoint and key to the YAML configuration"
          >
            <button
              type="button"
              disabled={busy}
              onClick={() => setConfirmClear(true)}
              className="btn btn-danger max-lg:h-10"
            >
              Clear override
            </button>
          </FormRow>
        </SettingsCard>
      )}

      {confirmClear && (
        <ConfirmDialog
          title="Clear the AI settings override?"
          tone="danger"
          confirmLabel="Clear override"
          busy={clear.isPending}
          error={clear.error instanceof Error ? clear.error : null}
          onClose={() => {
            if (!clear.isPending) setConfirmClear(false);
          }}
          onConfirm={() => clear.mutate()}
          message="The stored runtime key is deleted and the agent follows the YAML AI configuration again."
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
      description="AI for this org and the model provider it calls"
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
      Manage the agent's AI provider key and toggle AI per org at runtime —
      without editing YAML or restarting — and revert instantly. Available on
      Versus Enterprise.
    </EnterpriseLockedBody>
  );
}
