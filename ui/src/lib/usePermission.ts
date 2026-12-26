import { ApiError } from "@/lib/api";
import { useEffectiveRole } from "@/lib/useEffectiveRole";

// UserPermission names the permissions the pages check before offering a
// control: acting on incidents (resolve, assign, analyze, chat, runbooks) and
// changing how the agent runs (settings, tools, what it has learned).
export type UserPermission = "incidents:act" | "runtime:manage";

// permissionAllows reports whether a control may be offered. Only a list that
// lacks the permission refuses it. Without a list (community, a gateway-secret
// sign-in, a session still loading, an older server) the control stays, and
// the server decides when it is used.
export function permissionAllows(
  permissions: readonly string[] | null | undefined,
  permission: UserPermission,
): boolean {
  return !Array.isArray(permissions) || permissions.includes(permission);
}

// usePermission says whether the signed-in user may use a control that needs
// permission. Hide the control, or show its value read only, when it is false.
export function usePermission(permission: UserPermission): boolean {
  const { session } = useEffectiveRole();
  // The query keeps its last answer when a refresh fails. A refusal means that
  // session has ended, so its list no longer applies; after any other failure
  // (a dropped connection) it still does.
  const ended =
    session.error instanceof ApiError &&
    [401, 403, 404].includes(session.error.status);
  return ended || permissionAllows(session.data?.permissions, permission);
}
