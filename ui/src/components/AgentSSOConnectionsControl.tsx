import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AlertCircle,
  AlertTriangle,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  Lock,
  Pencil,
  Plus,
  Trash2,
} from "lucide-react";
import {
  ApiError,
  api,
  type SSOConnectionInput,
  type SSOConnectionType,
  type SSOConnectionView,
  type SSOConnectionsEnvelope,
  type SSOPolicyEnvelope,
  type SSOPolicyInput,
} from "@/lib/api";
import { noEncryptionKeyMessage } from "@/lib/agentAI";
import { clientSecretRequiredMessage } from "@/lib/agentChannels";
import { classifySsoError, formatList, parseList, type SsoErrorState } from "@/lib/ssoConfig";
import { useDeploymentOrg } from "@/lib/useDeploymentOrg";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { adminGateState } from "@/lib/role";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { CardPad, SettingsCard, SettingsFooter } from "@/components/settings/SettingsCard";
import { FormRow, SETTINGS_INPUT, Switch } from "@/components/settings/FormControls";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

// AgentSSOConnectionsControl — the operator surface for the Enterprise
// multi-IdP "connections" (the Keycloak-style identity-provider list). An org
// may register SEVERAL named connections — Google, Azure AD (Microsoft Entra),
// or a generic OIDC issuer — each rendered as one "Sign in with …" button on
// the login screen. It reads /enterprise/api/sso/:org/connections and lets an
// admin add / edit / delete a connection and seal its client secret.
//
// This is the single, canonical SSO/identity panel: it also owns the
// login-enforcement policy (require_sso / require_mfa) as an "Enforcement"
// subsection, so the admin page renders ONE SSO section.
//
// Every request rides the SSO session cookie and is authorized by the caller's
// RBAC role (sso:manage, held by admin/owner). The
// panel is gated on the caller's effective role (useEffectiveRole):
//   not enterprise        → locked Enterprise upsell (no panel)
//   no SSO session         → "sign in to manage" notice
//   viewer / responder     → read-only "requires the admin role" notice
//   admin / owner          → the live connections + enforcement panel
//
// The client secret is NEVER persisted to browser storage — it lives in a
// transient field, is sent on the single PUT (omitted when blank, preserving
// the existing seal), then cleared. The server returns only the masked last4.

const TYPE_LABELS: Record<SSOConnectionType, string> = {
  google: "Google",
  azure: "Microsoft Entra (Azure AD)",
  oidc: "Generic OIDC",
};

export function AgentSSOConnectionsControl() {
  const qc = useQueryClient();
  const toast = useToast();
  // The org is sourced from the LICENSE_KEY via the pre-auth /deployment
  // route, not a hardcoded "default". It is not operator-selectable — this
  // panel targets the deployment's own org.
  const dep = useDeploymentOrg();
  const org = dep.data?.org ?? "";
  // The caller's effective RBAC role (from the SSO session whoami) gates the
  // whole panel — managing IdPs requires sso:manage (admin/owner).
  const access = useEffectiveRole();
  const gate = adminGateState({
    loading: access.loading,
    enterprise: access.enterprise,
    hasSession: access.hasSession,
    isAdmin: access.isAdmin,
  });
  const [editing, setEditing] = useState<string | null>(null); // conn id | "__new__" | null

  const conns = useQuery<SSOConnectionsEnvelope>({
    queryKey: ["sso-connections", org],
    queryFn: () => api.listSSOConnections(org),
    // Only an admin issues the privileged GET (fail closed for viewers).
    enabled: !!org && gate === "admin",
    retry: (count, err) => {
      if (err instanceof ApiError && [401, 403, 404, 503].includes(err.status)) {
        return false;
      }
      return count < 1;
    },
  });

  // The /deployment probe is itself license-gated: a community/unlicensed
  // binary 403s it (and an OSS build has no route → 404). Treat that as "not
  // enterprise" and render the locked upsell, same as a connections 403.
  const depLocked =
    dep.error instanceof ApiError && [403, 404].includes(dep.error.status);
  const state: SsoErrorState | null = conns.error ? classifySsoError(conns.error) : null;

  if (depLocked || gate === "locked" || state === "locked") {
    return (
      <ConnShell muted>
        <CardPad>
          <EnterpriseLockedBody as="h4" title="Multi-identity SSO">
            Register several identity providers — Google, Microsoft Entra, or any
            OIDC issuer — each a one-click sign-in button on the login screen.
          </EnterpriseLockedBody>
        </CardPad>
      </ConnShell>
    );
  }

  // Still resolving which org this single-tenant binary serves, or the session
  // role.
  if (dep.isPending || gate === "loading") {
    return (
      <ConnShell>
        <CardPad><LoadingRow /></CardPad>
      </ConnShell>
    );
  }

  // The deployment-org probe failed for a non-locked reason — surface it.
  if (dep.error || !org) {
    return (
      <ConnShell>
        <CardPad><ErrorRow error={dep.error} retry={() => dep.refetch()} /></CardPad>
      </ConnShell>
    );
  }

  // Role gate: enterprise binary, but the caller may not manage SSO config.
  if (gate === "sign-in") {
    return (
      <ConnShell>
        <CardPad><AdminAccessNotice reason="sign-in" /></CardPad>
      </ConnShell>
    );
  }
  if (gate === "read-only") {
    return (
      <ConnShell>
        <CardPad><AdminAccessNotice reason="role" /></CardPad>
      </ConnShell>
    );
  }

  const invalidate = () => qc.invalidateQueries({ queryKey: ["sso-connections", org] });

  const list = conns.data?.connections ?? [];
  // The server refuses require_sso without an enabled IdP, so the Enforcement
  // subsection only appears once at least one connection is enabled.
  const hasEnabledConnection = list.some((c) => c.enabled);

  const loaded = state !== "forbidden" && !conns.isPending && state !== "error" && !!conns.data;
  const editingView = editing && editing !== "__new__" ? list.find((c) => c.id === editing) ?? null : null;
  const closeEditor = () => setEditing(null);

  return (
    <>
      <ConnShell
        meta={
          loaded && (
            <button
              type="button"
              disabled={editing !== null}
              onClick={() => setEditing("__new__")}
              className="btn max-lg:h-10"
              aria-label="Add identity provider"
            >
              <Plus size={14} aria-hidden />
              Add
            </button>
          )
        }
      >
        {state === "forbidden" ? (
          <CardPad>
            <AdminAccessNotice reason="role" />
          </CardPad>
        ) : conns.isPending ? (
          <CardPad>
            <LoadingRow />
          </CardPad>
        ) : state === "error" || !conns.data ? (
          <CardPad>
            <ErrorRow error={conns.error} retry={() => conns.refetch()} />
          </CardPad>
        ) : list.length === 0 ? (
          <CardPad className="text-xs text-ink-300">No identity providers yet</CardPad>
        ) : (
          list.map((c) => (
            <ConnectionRow
              key={c.id}
              org={org}
              conn={c}
              toast={toast}
              editing={editing === c.id}
              disabled={editing !== null}
              onEdit={() => setEditing(c.id)}
              onChanged={invalidate}
            />
          ))
        )}
      </ConnShell>

      {loaded && (editing === "__new__" || editingView) && (
        <ConnectionEditor
          key={editing ?? ""}
          org={org}
          view={editingView}
          toast={toast}
          onDone={() => {
            closeEditor();
            invalidate();
          }}
          onCancel={closeEditor}
        />
      )}

      {/* Enforcement: require_sso / require_mfa. The ONE place SSO is
          configured. Only shown once an IdP is enabled — the server refuses
          require_sso without an enabled IdP. */}
      {conns.data && hasEnabledConnection && (
        <SSOEnforcementControl org={org} toast={toast} disabled={false} />
      )}
    </>
  );
}

function ConnectionRow({
  org,
  conn,
  toast,
  editing,
  disabled,
  onEdit,
  onChanged,
}: {
  org: string;
  conn: SSOConnectionView;
  toast: ReturnType<typeof useToast>;
  editing: boolean;
  disabled: boolean;
  onEdit: () => void;
  onChanged: () => void;
}) {
  const [confirmDel, setConfirmDel] = useState(false);
  const del = useMutation({
    mutationFn: () => api.deleteSSOConnection(org, conn.id),
    onSuccess: () => {
      toast.push({ title: `Removed “${conn.display_name}”`, tone: "ok" });
      setConfirmDel(false);
      onChanged();
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't remove connection",
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  return (
    <div
      className={
        editing
          ? "relative flex items-center justify-between gap-3 bg-accent-subtle/40 px-4 py-3 before:absolute before:inset-y-0 before:left-0 before:w-0.5 before:bg-accent-bright"
          : "flex items-center justify-between gap-3 px-4 py-3"
      }
    >
      <div className="min-w-0">
        <div className="flex items-center gap-2">
          <span className="truncate text-xs font-medium text-ink-100">
            {conn.display_name}
          </span>
          <span className={`pill ${conn.enabled ? "pill-good" : ""}`}>
            {conn.enabled ? "Enabled" : "Disabled"}
          </span>
        </div>
        <div className="mt-0.5 truncate text-2xs text-ink-400">
          {TYPE_LABELS[conn.type]}, {conn.issuer}
        </div>
      </div>
      {editing ? (
        <span className="pill pill-accent">Editing</span>
      ) : (
        <div className="flex shrink-0 items-center gap-1">
          <button
            type="button"
            disabled={disabled}
            onClick={onEdit}
            className="rounded-control p-1.5 text-ink-300 hover:bg-ink-600 hover:text-ink-100 disabled:opacity-50"
            aria-label={`Edit ${conn.display_name}`}
          >
            <Pencil size={14} aria-hidden />
          </button>
          <button
            type="button"
            disabled={disabled}
            onClick={() => setConfirmDel(true)}
            className="rounded-control p-1.5 text-ink-300 hover:bg-sev-critical/15 hover:text-sev-critical disabled:opacity-50"
            aria-label={`Remove ${conn.display_name}`}
          >
            <Trash2 size={14} aria-hidden />
          </button>
        </div>
      )}

      {confirmDel && (
        <ConfirmDialog
          title="Remove this identity provider?"
          tone="danger"
          confirmLabel="Remove"
          busy={del.isPending}
          error={del.error instanceof Error ? del.error : null}
          message={
            <>
              This removes{" "}
              <span className="font-mono text-ink-100">{conn.display_name}</span>{" "}
              and its sign-in button. Users with other providers are unaffected.
            </>
          }
          onConfirm={() => del.mutate()}
          onClose={() => {
            if (!del.isPending) setConfirmDel(false);
          }}
        />
      )}
    </div>
  );
}

// ConnectionEditor — the add / edit form for one connection. `view` null means
// "add". The type picker drives which issuer field shows: google derives its
// issuer, azure takes a directory (tenant) id, oidc takes an explicit issuer.
function ConnectionEditor({
  org,
  view,
  toast,
  onDone,
  onCancel,
}: {
  org: string;
  view: SSOConnectionView | null;
  toast: ReturnType<typeof useToast>;
  onDone: () => void;
  onCancel: () => void;
}) {
  const isNew = view === null;

  const [id, setId] = useState(view?.id ?? "");
  const [type, setType] = useState<SSOConnectionType>(view?.type ?? "google");
  const [displayName, setDisplayName] = useState(view?.display_name ?? "");
  const [enabled, setEnabled] = useState(view?.enabled ?? true);
  const [clientId, setClientId] = useState(view?.client_id ?? "");
  const [secretInput, setSecretInput] = useState("");
  const [showSecret, setShowSecret] = useState(false);
  const [redirectUrl, setRedirectUrl] = useState(
    view?.redirect_url ??
      `${window.location.origin}/enterprise/api/sso/${org}/callback`,
  );
  const [azureTenant, setAzureTenant] = useState(view?.azure_tenant ?? "");
  const [issuer, setIssuer] = useState(view?.issuer ?? "");
  const [scopes, setScopes] = useState(formatList(view?.scopes));
  const [domains, setDomains] = useState(formatList(view?.allowed_domains ?? []));

  // Re-sync when the authoritative view changes (edit of a different row).
  useEffect(() => {
    if (!view) return;
    setId(view.id);
    setType(view.type);
    setDisplayName(view.display_name);
    setEnabled(view.enabled);
    setClientId(view.client_id);
    setSecretInput("");
    setShowSecret(false);
    setRedirectUrl(view.redirect_url);
    setAzureTenant(view.azure_tenant ?? "");
    setIssuer(view.type === "oidc" ? view.issuer : "");
    setScopes(formatList(view.scopes));
    setDomains(formatList(view.allowed_domains));
  }, [view]);

  const save = useMutation({
    mutationFn: () => {
      const slug = (isNew ? id : view!.id).trim().toLowerCase();
      const input: SSOConnectionInput = {
        type,
        display_name: displayName.trim(),
        enabled,
        client_id: clientId.trim(),
        client_secret: secretInput.trim() || undefined,
        redirect_url: redirectUrl.trim(),
        scopes: parseList(scopes),
        allowed_domains: parseList(domains),
        azure_tenant: type === "azure" ? azureTenant.trim() : undefined,
        issuer: type === "oidc" ? issuer.trim() : undefined,
      };
      return api.setSSOConnection(org, slug, input);
    },
    onSuccess: () => {
      toast.push({ title: "Identity provider saved", tone: "ok" });
      setSecretInput("");
      onDone();
    },
    onError: (err) => {
      if (noEncryptionKeyMessage(err)) {
        setSecretInput("");
        return;
      }
      if (clientSecretRequiredMessage(err)) return; // shown at the secret field
      toast.push({
        title: "Couldn't save identity provider",
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const busy = save.isPending;
  const noKeyMsg = noEncryptionKeyMessage(save.error);
  const secretError = secretInput.trim() ? null : clientSecretRequiredMessage(save.error);
  const parsedDomains = parseList(domains);
  const rejectAll = parsedDomains.length === 0;
  const idInvalid = isNew && id.trim() !== "" && !/^[a-z0-9][a-z0-9_-]{0,63}$/.test(id.trim().toLowerCase());

  const issuerNote =
    type === "google"
      ? "Issuer is derived from accounts.google.com"
      : type === "azure"
        ? "Issuer is derived from your tenant"
        : "Issuer comes from the discovery URL";

  return (
    <SettingsCard
      tone="editing"
      testId="sso-connection-editor"
      icon={isNew ? <Plus size={15} /> : <Pencil size={15} />}
      title={isNew ? "Add identity provider" : `Edit ${view!.display_name}`}
      description={issuerNote}
      footer={
        <SettingsFooter hint="The secret is never kept in your browser">
          <button type="button" disabled={busy} onClick={onCancel} className="btn max-lg:h-10">
            Cancel
          </button>
          <button
            type="button"
            disabled={busy || idInvalid || (isNew && id.trim() === "")}
            onClick={() => save.mutate()}
            className="btn btn-primary max-lg:h-10"
          >
            {save.isPending ? "Saving…" : isNew ? "Add provider" : "Save"}
          </button>
        </SettingsFooter>
      }
    >
      <FormRow label="Provider" htmlFor="conn-type" help={isNew ? undefined : "Fixed after the provider is created"}>
        <select
          id="conn-type"
          value={type}
          disabled={busy || !isNew}
          onChange={(e) => setType(e.target.value as SSOConnectionType)}
          className={`${SETTINGS_INPUT} max-w-xs`}
        >
          <option value="google">Google</option>
          <option value="azure">Microsoft Entra (Azure AD)</option>
          <option value="oidc">Generic OIDC (issuer URL)</option>
        </select>
      </FormRow>

      {/* Connection id (slug) — fixed after creation */}
      {isNew && (
        <FormRow
          label="Connection ID"
          htmlFor="conn-id"
          help="Short lowercase name used in the sign-in address"
          error={idInvalid ? "ID must be 1–64 chars of lowercase letters, digits, “-” or “_”." : undefined}
          errorId="conn-id-error"
        >
          <input
            id="conn-id"
            type="text"
            autoComplete="off"
            placeholder="google"
            value={id}
            disabled={busy}
            aria-invalid={idInvalid}
            aria-describedby={idInvalid ? "conn-id-error" : undefined}
            onChange={(e) => setId(e.target.value)}
            className={`${SETTINGS_INPUT} max-w-xs`}
          />
        </FormRow>
      )}

      <FormRow label="Display name" htmlFor="conn-name" help="Shown on the Sign in with button">
        <input
          id="conn-name"
          type="text"
          autoComplete="off"
          placeholder={TYPE_LABELS[type]}
          value={displayName}
          disabled={busy}
          onChange={(e) => setDisplayName(e.target.value)}
          className={`${SETTINGS_INPUT} max-w-md`}
        />
      </FormRow>

      {type === "azure" && (
        <FormRow label="Directory (tenant) ID" htmlFor="conn-tenant" help="Blank uses the multi-tenant common authority">
          <input
            id="conn-tenant"
            type="text"
            autoComplete="off"
            placeholder="00000000-0000-0000-0000-000000000000"
            value={azureTenant}
            disabled={busy}
            onChange={(e) => setAzureTenant(e.target.value)}
            className={`${SETTINGS_INPUT} max-w-md`}
          />
        </FormRow>
      )}

      {type === "oidc" && (
        <FormRow label="Issuer (discovery URL of your identity provider)" htmlFor="conn-issuer">
          <input
            id="conn-issuer"
            type="url"
            autoComplete="off"
            inputMode="url"
            placeholder="https://accounts.example.com"
            value={issuer}
            disabled={busy}
            onChange={(e) => setIssuer(e.target.value)}
            className={`${SETTINGS_INPUT} max-w-lg`}
          />
        </FormRow>
      )}

      <FormRow label="Client ID" htmlFor="conn-client-id" help="From the provider console">
        <input
          id="conn-client-id"
          type="text"
          autoComplete="off"
          value={clientId}
          disabled={busy}
          onChange={(e) => setClientId(e.target.value)}
          className={`${SETTINGS_INPUT} max-w-md`}
        />
      </FormRow>

      {/* Client secret (transient) */}
      <FormRow
        label="Client secret"
        htmlFor="conn-secret"
        help={view?.client_secret_set && !secretError ? "Leave blank to keep the current secret" : undefined}
        error={secretError ?? undefined}
        errorId="conn-secret-error"
      >
        <div className="relative max-w-md">
          <input
            id="conn-secret"
            type={showSecret ? "text" : "password"}
            autoComplete="off"
            aria-invalid={secretError ? true : undefined}
            aria-describedby={secretError ? "conn-secret-error" : undefined}
            placeholder={view?.client_secret_set && !secretError ? "•••• stored" : "client secret"}
            value={secretInput}
            disabled={busy}
            onChange={(e) => setSecretInput(e.target.value)}
            className={`${SETTINGS_INPUT} pr-9`}
          />
          <button
            type="button"
            aria-label={showSecret ? "Hide client secret" : "Show client secret"}
            aria-pressed={showSecret}
            className="absolute right-1 top-1/2 -translate-y-1/2 rounded-control p-1.5 text-ink-300 hover:bg-ink-600 hover:text-ink-100"
            onClick={() => setShowSecret((s) => !s)}
          >
            {showSecret ? <EyeOff size={13} aria-hidden /> : <Eye size={13} aria-hidden />}
          </button>
        </div>
      </FormRow>

      <FormRow label="Redirect URL (callback)" htmlFor="conn-redirect" help="Register this URL with the provider">
        <input
          id="conn-redirect"
          type="url"
          autoComplete="off"
          inputMode="url"
          value={redirectUrl}
          disabled={busy}
          onChange={(e) => setRedirectUrl(e.target.value)}
          className={`${SETTINGS_INPUT} max-w-lg`}
        />
      </FormRow>

      <FormRow label="Scopes" htmlFor="conn-scopes" help="Comma or space list, openid implied">
        <input
          id="conn-scopes"
          type="text"
          autoComplete="off"
          placeholder="email, profile"
          value={scopes}
          disabled={busy}
          onChange={(e) => setScopes(e.target.value)}
          className={`${SETTINGS_INPUT} max-w-md`}
        />
      </FormRow>

      <FormRow label="Allowed email domains" htmlFor="conn-domains" help="Comma or space separated">
        <input
          id="conn-domains"
          type="text"
          autoComplete="off"
          placeholder="acme.com, example.org"
          value={domains}
          disabled={busy}
          onChange={(e) => setDomains(e.target.value)}
          className={`${SETTINGS_INPUT} max-w-md`}
        />
        {rejectAll && (
          <div
            role="alert"
            className="mt-2 flex max-w-md items-start gap-2 rounded-control border border-sev-warn/40 bg-sev-warn/10 p-3 text-xs"
          >
            <AlertTriangle size={14} className="mt-0.5 shrink-0 text-sev-warning-text" aria-hidden />
            <div>
              <p className="font-medium text-ink-100">
                No allowed domains — every login will be rejected
              </p>
              <p className="mt-0.5 text-ink-300">
                Add at least one domain to let people sign in.
              </p>
            </div>
          </div>
        )}
      </FormRow>

      <FormRow label="Enabled" htmlFor="conn-enabled" align="center" help="Shows this provider on the login page">
        <Switch id="conn-enabled" checked={enabled} disabled={busy} onChange={setEnabled} />
      </FormRow>

      {/* no_encryption_key (422) */}
      {noKeyMsg && (
        <CardPad>
          <div
            role="alert"
            className="flex items-start gap-2 rounded-control border border-sev-warn/40 bg-sev-warn/10 p-3 text-xs"
          >
            <AlertCircle size={14} className="mt-0.5 shrink-0 text-sev-warning-text" aria-hidden />
            <div>
              <p className="font-medium text-ink-100">Server can't store the client secret</p>
              <p className="mt-0.5 text-ink-300">{noKeyMsg}</p>
            </div>
          </div>
        </CardPad>
      )}
    </SettingsCard>
  );
}

// LoadingRow — the "reading identity providers…" spinner row.
function LoadingRow() {
  return (
    <div className="flex items-center gap-2 text-xs text-ink-400">
      <Loader2 size={14} className="animate-spin" />
      Reading identity providers…
    </div>
  );
}

function ErrorRow({ error, retry }: { error: unknown; retry: () => void }) {
  return (
    <div className="flex items-center justify-between gap-3 text-xs">
      <span className="flex items-center gap-1.5 text-sev-critical">
        <AlertCircle size={13} />
        {errorSentence(error, "Couldn't read identity providers.")}
      </span>
      <button className="btn" onClick={retry}>
        Retry
      </button>
    </div>
  );
}

// SSOEnforcementControl — the per-org human-access enforcement toggle,
// absorbed from the retired single-IdP settings form so the multi-IdP panel is
// the single SSO surface. "Enforce SSO" requires human users to sign in through
// a configured IdP; the built-in default admin stays available as a break-glass
// account, and the gateway secret is OSS machine/data-plane only (never a human
// login on a licensed binary). With SSO enforced, "require MFA" is the LIVE
// multi-factor gate. Sign-in is never refused: a session the IdP did not report
// as multi-factor keeps its role but is denied privileged actions, and the
// built-in admin is exempt. It reads/writes
// /enterprise/api/sso/:org/policy over the SSO session cookie, authorized by the
// caller's RBAC role (sso:manage), the same as the connections list. Mounted
// only when at least one IdP is enabled, so the server's `sso_not_configured`
// guard can never trip from here.
function SSOEnforcementControl({
  org,
  toast,
  disabled,
}: {
  org: string;
  toast: ReturnType<typeof useToast>;
  disabled: boolean;
}) {
  const qc = useQueryClient();
  const pol = useQuery<SSOPolicyEnvelope>({
    queryKey: ["sso-policy", org],
    queryFn: () => api.getSSOPolicy(org),
    retry: (count, err) => {
      if (err instanceof ApiError && [401, 403, 404, 503].includes(err.status)) {
        return false;
      }
      return count < 1;
    },
  });

  const requireSSO = pol.data?.policy.require_sso ?? false;
  const requireMFA = pol.data?.policy.require_mfa ?? false;

  const save = useMutation({
    mutationFn: (input: SSOPolicyInput) => api.setSSOPolicy(org, input),
    onSuccess: (data) => {
      qc.setQueryData(["sso-policy", org], data);
      toast.push({
        title: data.policy.require_sso
          ? "SSO enforced for human sign-in"
          : "SSO enforcement turned off",
        tone: "ok",
      });
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't update the login policy",
        description: errorSentence(err),
        tone: "error",
      });
    },
  });

  const busy = disabled || pol.isFetching || save.isPending;

  return (
    <SettingsCard
      icon={<Lock size={15} />}
      title="Login enforcement"
      description="How people sign in to this deployment"
      meta={
        save.isPending ? (
          <span role="status" className="inline-flex items-center gap-1.5 text-2xs text-ink-300">
            <Loader2 size={11} className="animate-spin" aria-hidden />
            Saving…
          </span>
        ) : (
          <span className="text-2xs text-ink-300">Saves on change</span>
        )
      }
    >
      <FormRow
        label="Enforce single sign-on (SSO)"
        htmlFor="sso-require"
        align="center"
        help={
          <>
            People must sign in through your identity provider
            <br />
            The default admin can still sign in in an emergency
          </>
        }
      >
        <Switch
          button
          id="sso-require"
          checked={requireSSO}
          disabled={busy}
          onChange={(on) =>
            save.mutate({
              require_sso: on,
              // dropping require_sso clears require_mfa (it has no meaning alone)
              require_mfa: on ? requireMFA : false,
            })
          }
        />
      </FormRow>

      {requireSSO && (
        <FormRow
          label="Also require multi-factor sign-in (MFA)"
          htmlFor="sso-require-mfa"
          align="center"
          help="Sessions without MFA keep their role but lose privileged actions"
        >
          <Switch
            button
            id="sso-require-mfa"
            checked={requireMFA}
            disabled={busy}
            onChange={(on) => save.mutate({ require_sso: true, require_mfa: on })}
          />
        </FormRow>
      )}
    </SettingsCard>
  );
}

// ConnShell — the surface every state renders inside; the section heading comes
// from the Admin settings layout.
function ConnShell({
  children,
  meta,
  muted,
}: {
  children: React.ReactNode;
  meta?: React.ReactNode;
  muted?: boolean;
}) {
  return (
    <SettingsCard
      icon={<KeyRound size={15} />}
      title="Identity providers"
      description="Each enabled provider adds a sign-in button to the login page"
      meta={meta}
      muted={muted}
    >
      {children}
    </SettingsCard>
  );
}
