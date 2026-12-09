import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AlertCircle,
  Loader2,
  ShieldCheck,
  ShieldOff,
  Users,
} from "lucide-react";
import {
  ApiError,
  api,
  type BootstrapAdminStatus,
  type MemberRole,
  type MembersEnvelope,
  type MemberView,
} from "@/lib/api";
import {
  ASSIGNABLE_ROLES,
  adminGateState,
  bootstrapAdminAction,
  roleLabel,
  type AssignableRole,
} from "@/lib/role";
import { isNoOtherAdminError } from "@/lib/localAdmin";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { AdminAccessNotice } from "@/components/AdminAccessNotice";
import { EnterpriseLockedBody } from "@/components/EnterpriseLocked";
import { CardPad, SettingsCard } from "@/components/settings/SettingsCard";
import { ValueList, ValueRow } from "@/components/settings/ReadOnlyValues";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useToast } from "@/components/toastContext";

// AdminMembersControl — the operator surface for Enterprise RBAC membership.
// It lists provisioned members joined with their EFFECTIVE role and lets
// an admin assign a direct role to a member, plus manage the deployment's
// "default admin user" (the built-in non-SSO root account created on first
// licensed boot).
//
// Every request rides the SSO session cookie and is authorized by the caller's
// RBAC role (roles:manage, held by admin/owner).
// The panel is gated on the caller's effective role (useEffectiveRole):
//   not enterprise        → locked Enterprise upsell (no panel)
//   no SSO session         → "sign in to manage" notice
//   viewer / responder     → read-only "requires the admin role" notice
//   admin / owner          → the live members + default-admin panel
//
// Two no-lockout / no-escalation guards live here on top of the server's:
//   1. the caller cannot change their OWN role (the select is disabled for the
//      self row) — so an admin can never accidentally strand themselves.
//   2. "Disable default admin" is only offered when the server reports it is
//      safe (can_disable); the server still refuses (422 no_other_admin) if the
//      last admin would be lost.
export function AdminMembersControl() {
  const qc = useQueryClient();
  const toast = useToast();
  const access = useEffectiveRole();
  const org = access.org ?? "";
  const gate = adminGateState({
    loading: access.loading,
    enterprise: access.enterprise,
    hasSession: access.hasSession,
    isAdmin: access.isAdmin,
  });
  // The caller's own subject — used to refuse self role-changes (no lockout).
  const selfSubject = access.session.data?.subject ?? "";

  const members = useQuery<MembersEnvelope>({
    queryKey: ["rbac-members", org],
    queryFn: () => api.listRbacMembers(org),
    // Only an admin issues the privileged GET (fail closed for viewers).
    enabled: gate === "admin" && !!org,
    retry: (count, err) => {
      if (err instanceof ApiError && [401, 403, 404, 503].includes(err.status)) {
        return false;
      }
      return count < 1;
    },
  });

  const bootstrap = useQuery<BootstrapAdminStatus>({
    queryKey: ["rbac-bootstrap-admin", org],
    queryFn: () => api.getBootstrapAdmin(org),
    enabled: gate === "admin" && !!org,
    retry: (count, err) => {
      if (err instanceof ApiError && [401, 403, 404, 503].includes(err.status)) {
        return false;
      }
      return count < 1;
    },
  });

  const [pendingSubject, setPendingSubject] = useState<string | null>(null);
  const [confirmDisable, setConfirmDisable] = useState(false);

  const setRole = useMutation({
    mutationFn: (vars: { subject: string; role: MemberRole }) =>
      api.setMemberRole(org, vars.subject, vars.role),
    onMutate: (vars) => setPendingSubject(vars.subject),
    onSuccess: (_data, vars) => {
      toast.push({
        title: `Role updated to ${roleLabel(vars.role)}`,
        tone: "ok",
      });
      qc.invalidateQueries({ queryKey: ["rbac-members", org] });
      qc.invalidateQueries({ queryKey: ["rbac-bootstrap-admin", org] });
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't change the role",
        description: err instanceof Error ? err.message : String(err),
        tone: "error",
      });
    },
    onSettled: () => setPendingSubject(null),
  });

  const disableAdmin = useMutation({
    mutationFn: () => api.disableBootstrapAdmin(org),
    onSuccess: () => {
      toast.push({ title: "Default admin user disabled", tone: "ok" });
      setConfirmDisable(false);
      qc.invalidateQueries({ queryKey: ["rbac-bootstrap-admin", org] });
      qc.invalidateQueries({ queryKey: ["rbac-members", org] });
    },
    onError: (err) => {
      // The no-lockout refusal (422 no_other_admin) is surfaced IN THE DOM on
      // the card (G3) as well as the toast — keep the dialog open so the in-card
      // message and the dialog error both explain the block.
      toast.push({
        title: "Couldn't disable the default admin",
        description: err instanceof Error ? err.message : String(err),
        tone: "error",
      });
    },
  });

  const enableAdmin = useMutation({
    mutationFn: () => api.enableBootstrapAdmin(org),
    onSuccess: () => {
      toast.push({ title: "Default admin user enabled", tone: "ok" });
      qc.invalidateQueries({ queryKey: ["rbac-bootstrap-admin", org] });
      qc.invalidateQueries({ queryKey: ["rbac-members", org] });
    },
    onError: (err) => {
      toast.push({
        title: "Couldn't enable the default admin",
        description: err instanceof Error ? err.message : String(err),
        tone: "error",
      });
    },
  });

  // ----- role gate (SSO session + RBAC role) ----------
  if (gate === "loading") {
    return (
      <MembersShell>
        <CardPad>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Checking access…
          </div>
        </CardPad>
      </MembersShell>
    );
  }
  if (gate === "locked") {
    return (
      <MembersShell muted>
        <CardPad>
          <EnterpriseLockedBody as="h4" title="Member & role management is an Enterprise capability">
            Assign roles to the people who sign in via SSO and manage the
            deployment's default admin. Available on Versus Enterprise.
          </EnterpriseLockedBody>
        </CardPad>
      </MembersShell>
    );
  }
  if (gate === "sign-in") {
    return (
      <MembersShell>
        <CardPad>
          <AdminAccessNotice reason="sign-in" />
        </CardPad>
      </MembersShell>
    );
  }
  if (gate === "read-only") {
    return (
      <MembersShell>
        <CardPad>
          <AdminAccessNotice reason="role" />
        </CardPad>
      </MembersShell>
    );
  }

  const count = members.data?.members.length;

  return (
    <>
      <BootstrapAdminCard
        query={bootstrap}
        onDisable={() => setConfirmDisable(true)}
        disabling={disableAdmin.isPending}
        disableError={disableAdmin.error}
        onEnable={() => enableAdmin.mutate()}
        enabling={enableAdmin.isPending}
      />
      <MembersShell
        meta={
          count !== undefined && (
            <span className="text-2xs tabular-nums text-ink-300">
              {count} {count === 1 ? "member" : "members"}
            </span>
          )
        }
      >
        {members.isPending ? (
          <CardPad>
            <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
              <Loader2 size={14} className="animate-spin" aria-hidden />
              Reading members…
            </div>
          </CardPad>
        ) : members.isError || !members.data ? (
          <CardPad className="flex items-center justify-between gap-3 text-xs">
            <span className="flex items-center gap-1.5 text-sev-critical">
              <AlertCircle size={13} />
              {members.error instanceof Error
                ? members.error.message
                : "Couldn't read members."}
            </span>
            <button className="btn" onClick={() => members.refetch()}>
              Retry
            </button>
          </CardPad>
        ) : (
          <MembersTable
            members={members.data.members}
            selfSubject={selfSubject}
            pendingSubject={pendingSubject}
            onChangeRole={(subject, role) => setRole.mutate({ subject, role })}
          />
        )}
      </MembersShell>

      {confirmDisable && (
        <ConfirmDialog
          title="Disable default admin user"
          tone="danger"
          confirmLabel="Disable default admin"
          busy={disableAdmin.isPending}
          error={
            disableAdmin.error instanceof Error ? disableAdmin.error : null
          }
          message={
            <>
              The built-in default admin
              {bootstrap.data?.username ? (
                <>
                  {" "}
                  (<span className="font-mono text-ink-100">{bootstrap.data.username}</span>)
                </>
              ) : null}{" "}
              will no longer be able to sign in. Roles already assigned to
              other members are unaffected. This is only allowed while another
              owner or admin exists.
            </>
          }
          onConfirm={() => disableAdmin.mutate()}
          onClose={() => {
            if (!disableAdmin.isPending) setConfirmDisable(false);
          }}
        />
      )}
    </>
  );
}

// BootstrapAdminCard — the "default admin user" panel. It reports whether the
// built-in default admin is configured and offers the no-lockout disable
// action only when the server says it is safe (can_disable). The server's
// no-lockout refusal (422 no_other_admin) is surfaced IN THE DOM here (G3), not
// only as a toast. A disabled admin can be re-enabled (owner break-glass).
function BootstrapAdminCard({
  query,
  onDisable,
  disabling,
  disableError,
  onEnable,
  enabling,
}: {
  query: ReturnType<typeof useQuery<BootstrapAdminStatus>>;
  onDisable: () => void;
  disabling: boolean;
  disableError: unknown;
  onEnable: () => void;
  enabling: boolean;
}) {
  if (query.isPending) {
    return (
      <AdminUserCard>
        <CardPad>
          <div role="status" className="flex items-center gap-2 text-xs text-ink-400">
            <Loader2 size={14} className="animate-spin" aria-hidden />
            Reading default admin…
          </div>
        </CardPad>
      </AdminUserCard>
    );
  }
  if (query.isError || !query.data) {
    return (
      <AdminUserCard>
        <CardPad className="flex items-center justify-between gap-3 text-xs">
          <span className="flex items-center gap-1.5 text-sev-critical">
            <AlertCircle size={13} />
            Couldn't read the default admin status.
          </span>
          <button className="btn" onClick={() => query.refetch()}>
            Retry
          </button>
        </CardPad>
      </AdminUserCard>
    );
  }

  const status = query.data;
  const action = bootstrapAdminAction(status);

  if (action === "absent") {
    return (
      <AdminUserCard>
        <CardPad className="text-xs text-ink-300">
          No built-in default admin is configured for this deployment.
        </CardPad>
      </AdminUserCard>
    );
  }

  // The no-lockout block is shown in the DOM (not just a toast) when disabling
  // is unsafe — either proactively (the server reported can_disable=false) or
  // after a 422 no_other_admin refusal from a disable attempt.
  const blockedNoOtherAdmin =
    action === "locked" || isNoOtherAdminError(disableError);

  return (
    <AdminUserCard
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-ink-500/40 px-4 py-3">
          <span className="mr-auto text-2xs text-ink-400">
            {action === "disabled" ? "The default admin cannot sign in" : "Allowed while another owner or admin exists"}
          </span>
          {action === "disabled" ? (
            <button
              className="btn max-lg:h-10"
              disabled={enabling}
              title="Re-enable the built-in default admin"
              onClick={onEnable}
            >
              {enabling ? (
                <Loader2 size={13} className="animate-spin" aria-hidden />
              ) : (
                <ShieldCheck size={13} aria-hidden />
              )}
              Enable default admin user
            </button>
          ) : (
            <button
              data-testid="builtin-admin-disable"
              className="btn btn-danger max-lg:h-10"
              disabled={action === "locked" || disabling}
              title={
                action === "locked"
                  ? "Add another owner or admin first — disabling now would lock everyone out."
                  : "Disable the built-in default admin"
              }
              onClick={onDisable}
            >
              <ShieldOff size={13} aria-hidden />
              Disable default admin user
            </button>
          )}
        </div>
      }
    >
      <ValueList>
        <ValueRow k="Username">
          <span className="inline-flex items-center gap-2">
            <span className="font-mono">{status.username}</span>
            {action === "disabled" ? (
              <span className="pill">Disabled</span>
            ) : (
              <span className="pill pill-good">Active</span>
            )}
          </span>
        </ValueRow>
      </ValueList>
      {blockedNoOtherAdmin && action !== "disabled" && (
        <CardPad className="py-2.5">
          <p
            data-testid="builtin-admin-no-other-admin"
            role="alert"
            className="text-2xs text-sev-warning-text"
          >
            Disabling is blocked: no other owner or admin exists yet. Grant the
            admin or owner role to another member first.
          </p>
        </CardPad>
      )}
    </AdminUserCard>
  );
}

// AdminUserCard is the "Default admin user" card every state renders in.
function AdminUserCard({ children, footer }: { children: React.ReactNode; footer?: React.ReactNode }) {
  return (
    <SettingsCard
      testId="builtin-admin-card"
      icon={<ShieldCheck size={15} />}
      title="Default admin user"
      description="The account that still signs in when SSO is down"
      footer={footer}
    >
      {children}
    </SettingsCard>
  );
}

// MembersTable — one row per provisioned member with a role selector. The
// selector is disabled for the caller's own row so an admin can never demote
// themselves into a lockout.
function MembersTable({
  members,
  selfSubject,
  pendingSubject,
  onChangeRole,
}: {
  members: MemberView[];
  selfSubject: string;
  pendingSubject: string | null;
  onChangeRole: (subject: string, role: MemberRole) => void;
}) {
  if (members.length === 0) {
    return (
      <CardPad className="text-xs text-ink-400">
        No members yet. People appear here after they first sign in via SSO.
      </CardPad>
    );
  }

  return (
    <MembersCollection
      members={members}
      selfSubject={selfSubject}
      pendingSubject={pendingSubject}
      onChangeRole={onChangeRole}
    />
  );
}

function MembersCollection({
  members,
  selfSubject,
  pendingSubject,
  onChangeRole,
}: {
  members: MemberView[];
  selfSubject: string;
  pendingSubject: string | null;
  onChangeRole: (subject: string, role: MemberRole) => void;
}) {
  // One table; on a phone each row stacks (email, then name and sign-in,
  // then a full-width role select) so nothing scrolls sideways.
  return (
    <table className="ddt max-lg:block">
      <thead className="max-lg:hidden">
        <tr>
          <th className="!pl-4">Email</th>
          <th>Name</th>
          <th>Connection</th>
          <th>Role</th>
        </tr>
      </thead>
      <tbody className="max-lg:block">
        {members.map((m) => {
          const isSelf = m.subject === selfSubject;
          const busy = pendingSubject === m.subject;
          const current = normalizeRole(m.role);
          return (
            <tr
              key={m.subject}
              data-testid={`member-row-${m.subject}`}
              className="max-lg:flex max-lg:flex-wrap max-lg:items-center max-lg:gap-x-2 max-lg:gap-y-1 max-lg:border-b max-lg:border-ink-500/30 max-lg:px-4 max-lg:py-3"
            >
              <td className="align-middle text-ink-100 max-lg:block max-lg:w-full max-lg:border-0 max-lg:p-0 lg:!pl-4">
                {m.email || <span className="text-ink-400">—</span>}
              </td>
              <td className="align-middle text-ink-200 max-lg:block max-lg:border-0 max-lg:p-0 max-lg:text-2xs">
                {m.name || <span className="text-ink-400">—</span>}
              </td>
              <td className="align-middle text-ink-300 max-lg:block max-lg:border-0 max-lg:p-0 max-lg:text-2xs">
                {m.connection || <span className="text-ink-400">—</span>}
              </td>
              <td className="align-middle max-lg:mt-1 max-lg:block max-lg:w-full max-lg:border-0 max-lg:p-0">
                <div className="flex items-center gap-2">
                  <select
                    className="input w-36 max-lg:h-10 max-lg:w-full max-lg:text-base"
                    data-testid={`member-role-${m.subject}`}
                    aria-label={`Role for ${m.email || m.subject}`}
                    value={current}
                    disabled={isSelf || busy}
                    onChange={(e) =>
                      onChangeRole(m.subject, e.target.value as MemberRole)
                    }
                  >
                    {ASSIGNABLE_ROLES.map((r) => (
                      <option key={r} value={r}>
                        {roleLabel(r)}
                      </option>
                    ))}
                  </select>
                  {busy && (
                    <Loader2 size={13} className="animate-spin text-ink-400" aria-label="Saving" />
                  )}
                  {isSelf && (
                    <span className="text-2xs text-ink-400">you</span>
                  )}
                </div>
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

// normalizeRole maps an empty / unknown effective role to "viewer" (least
// privilege) so the selector always reflects a concrete, server-known value.
function normalizeRole(role: string | undefined): AssignableRole {
  const r = (role ?? "").trim().toLowerCase();
  return (ASSIGNABLE_ROLES as readonly string[]).includes(r)
    ? (r as AssignableRole)
    : "viewer";
}

// MembersShell — the surface every state renders inside; the section heading
// comes from the Admin settings layout.
function MembersShell({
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
      testId="members-control"
      icon={<Users size={15} />}
      title="Members"
      description="Role changes save as soon as you pick one"
      meta={meta}
      muted={muted}
    >
      {children}
    </SettingsCard>
  );
}
