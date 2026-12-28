import { readableLabel } from "@/lib/plainText";
import { useContext } from "react";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { LogOut, Menu, Moon, Sun } from "lucide-react";
import clsx from "clsx";
import {
  api,
  clearSecret,
  gatewaySessionLogout,
  getSsoSession,
  localLogout,
  ssoLogout,
} from "@/lib/api";
import { isLocalAdminSession } from "@/lib/localAdmin";
import { useOpenIncidentCount } from "@/lib/hooks";
import { formatOriginCounts } from "@/lib/incidentList";
import { countWindowLabel } from "@/lib/countWindow";
import { COUNT_UNAVAILABLE_LABEL } from "@/lib/incidentCounts";
import { useTheme } from "@/lib/theme";
import { roleLabel, isAdminRole } from "@/lib/role";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { badgeRole, retryUnlessForbidden, useAccess } from "@/lib/access";
import { agentModeTone, statusChipTone } from "@/lib/statusChipTone";
import { ShellContext } from "./shellContext";

// TopBar truth table (the old bar showed a red "Agent
// unreachable" alarm during its own initial load and treated "disabled"
// and "down" identically):
//   config says enable:false      → neutral gray "Agent off"
//   liveness loading (first time) → dim pulse, never red
//   liveness error ×3 consecutive → red "Unreachable"
//   liveness error <3             → amber "Reconnecting…"
//   ok                            → mode chip; the MODE is the status
//                                   (training=info, shadow=warn, detect=ok)
interface Props {
  title: string;
  subtitle?: string;
  /** The page's warnings, behind one icon beside the title. */
  warning?: React.ReactNode;
  actions?: React.ReactNode;
  /** A compact control (e.g. RefreshButton) placed in the right-hand group
      beside the theme toggle. Unlike `actions` it never wraps the bar onto a
      second row on narrow screens. */
  control?: React.ReactNode;
  showCountWindow?: boolean;
  /** Beside the title: the page's warnings icon. */
  titleAside?: React.ReactNode;
}

export function TopBar({
  title,
  subtitle,
  warning,
  actions,
  control,
  showCountWindow = true,
  titleAside,
}: Props) {
  const shell = useContext(ShellContext);
  // The incident count and the agent state are incident reads: a role that
  // cannot read incidents (finance) is never sent them, so the shell logs no
  // refused request on every page.
  const access = useAccess();
  const readsIncidents = access.mayRead("incidents");
  const { open, unavailable, originCounts, countWindow, countedAtHint } =
    useOpenIncidentCount(readsIncidents);
  const { theme, toggle } = useTheme();

  const config = useQuery({
    queryKey: ["agent-config"],
    queryFn: api.getAgentConfig,
    staleTime: 60_000,
    retry: retryUnlessForbidden,
    enabled: readsIncidents,
  });
  const windowLabel = countWindowLabel(countWindow, "short");
  // Only poll the agent liveness endpoint when the agent is actually enabled.
  // /api/agent/status does not exist when agent.enable=false, so polling it
  // would 404 forever and the chip would show "Reconnecting…" for a deployment
  // that is simply running without the agent. Gate on the config.
  const liveness = useQuery({
    queryKey: ["status-pulse"],
    queryFn: api.status,
    // Only once the config says the agent is on: while it loads, or when it
    // cannot be read, the route may not exist and a request would 404.
    enabled: readsIncidents && config.data?.enable === true,
    refetchInterval: () => (document.hidden ? false : 30_000),
    retry: 1,
  });

  return (
    <header
      className={clsx(
        "z-sticky flex shrink-0 items-center justify-between gap-1.5 border-b border-ink-600 bg-surface-sunken px-2 sm:gap-3 sm:px-4 lg:px-6",
        actions
          ? "min-h-14 flex-wrap py-2 sm:h-14 sm:flex-nowrap sm:py-0"
          : "h-14",
      )}
    >
      <div
        className={clsx(
          "flex min-w-0 items-center gap-1.5 sm:gap-3",
          actions && "basis-full sm:basis-auto",
        )}
      >
        <button
          aria-label="Open navigation"
          className="rounded-control p-1.5 text-ink-300 hover:bg-ink-700 hover:text-ink-100 lg:hidden"
          onClick={() => shell?.openDrawer()}
        >
          <Menu size={18} />
        </button>
        <div className="flex min-w-0 flex-1 items-baseline gap-3">
          <h1 className="min-w-0 flex-1 break-words text-base font-semibold text-ink-50 sm:flex-none sm:shrink-0 sm:whitespace-nowrap">{title}</h1>
          {subtitle && (
            <span className="hidden truncate text-xs text-ink-300 sm:inline">
              {subtitle}
            </span>
          )}
          {warning}
          {titleAside && <span className="flex shrink-0 self-center">{titleAside}</span>}
        </div>
      </div>

      <div
        data-testid={actions ? "topbar-actions" : undefined}
        className={clsx(
          "flex shrink-0 items-center gap-1.5 sm:gap-3",
          actions && "min-w-0 basis-full flex-wrap justify-end sm:basis-auto sm:flex-nowrap",
        )}
      >
        {actions}
        {control}
        <TopBarIdentity />
        <SignOutButton />
        <button
          aria-label={
            theme === "dark" ? "Switch to light theme" : "Switch to dark theme"
          }
          title={
            theme === "dark" ? "Switch to light theme" : "Switch to dark theme"
          }
          className="rounded-control p-1.5 text-ink-400 hover:bg-ink-700 hover:text-ink-100"
          onClick={toggle}
        >
          {theme === "dark" ? <Sun size={15} /> : <Moon size={15} />}
        </button>
        {unavailable && (
          <Link
            to="/incidents?status=open"
            aria-label={`Open incidents: ${COUNT_UNAVAILABLE_LABEL}`}
            title={COUNT_UNAVAILABLE_LABEL}
            className="flex items-center rounded-full bg-ink-600 px-2 py-0.5 text-2xs font-semibold tabular-nums text-ink-200 hover:bg-ink-500"
          >
            <span aria-hidden="true">—</span>
          </Link>
        )}
        {open !== undefined && open > 0 && (
          <Link
            to="/incidents?status=open"
            title={`${open} open in the ${windowLabel} window — AI-detected vs webhook/alerts${countedAtHint ? `, ${countedAtHint}` : ""}`}
            // The darker critical text token on the tint: AA in both themes, for the counts and the window alike.
            className="flex items-center gap-1.5 rounded-full bg-sev-critical/10 px-2 py-0.5 text-2xs font-semibold tabular-nums text-sev-critical-text hover:bg-sev-critical/20"
          >
            {formatOriginCounts(originCounts)?.map((part) => (
              <span key={part}>{part}</span>
            ))}
            {showCountWindow && (
              <span className="font-normal text-sev-critical-text">
                {windowLabel}
              </span>
            )}
          </Link>
        )}
        {access.can("incidents") && <AgentChip
          configLoading={config.isLoading || !access.ready}
          agentEnabled={config.data?.enable}
          mode={config.data?.mode}
          livenessLoading={liveness.isLoading}
          livenessError={liveness.isError}
          failures={liveness.failureCount}
        />}
      </div>
    </header>
  );
}

export function AgentChip({
  configLoading,
  agentEnabled,
  mode,
  livenessLoading,
  livenessError,
  failures,
}: {
  configLoading: boolean;
  agentEnabled?: boolean;
  mode?: string;
  livenessLoading: boolean;
  livenessError: boolean;
  failures: number;
}) {
  let cls = "border-ink-500 bg-ink-700 text-ink-300";
  let dot = "bg-ink-400";
  let label = "Agent status unknown";

  if (agentEnabled === false) {
    // Config says the agent is off — this is a deliberate state, not an
    // error. A 404 from the (unmounted) status endpoint must NOT surface as
    // "Reconnecting…"/"Unreachable", so this check comes first.
    label = "Agent off";
  } else if (livenessLoading || configLoading) {
    label = "Connecting…";
    dot = "motion-safe:animate-pulse bg-ink-300";
  } else if (livenessError) {
    if (failures >= 3) {
      label = "Unreachable";
      cls = statusChipTone.critical;
      dot = "bg-sev-critical";
    } else {
      label = "Reconnecting…";
      cls = statusChipTone.warn;
      dot = "motion-safe:animate-pulse bg-sev-warn";
    }
  } else if (mode) {
    label = readableLabel(mode);
    if (mode === "detect") {
      cls = agentModeTone.detect;
      dot = "bg-sev-ok";
    } else if (mode === "shadow") {
      cls = agentModeTone.shadow;
      dot = "bg-sev-warn";
    } else {
      cls = agentModeTone.training;
      dot = "bg-sev-info";
    }
  }

  return (
    <Link
      to="/agent"
      className={clsx(
        "hidden items-center gap-1.5 rounded-full border px-2 py-0.5 text-2xs font-medium sm:inline-flex",
        cls,
      )}
    >
      <span aria-hidden className={clsx("h-1.5 w-1.5 rounded-full", dot)} />
      {label}
    </Link>
  );
}

// SignOutButton relocates the former sidebar sign-out into the top bar, next
// to TopBarIdentity. It reuses the EXACT revoke-then-clear handler the sidebar
// used: revoke any established enterprise session (HttpOnly cookie) before
// clearing local state — clearing the secret alone leaves the cookie valid and
// AuthGate would re-admit on reload. The deployment-org probe 403s on a
// community/OSS binary (no SSO) and is simply skipped, so a gateway-secret-only
// operator just clears the secret. A BUILT-IN default-admin (local) session is
// revoked via the local-admin logout route; an SSO session via the SSO route.
// Both revoke the same shared session cookie, so the SSO route is a safe
// fallback when the session kind can't be determined.
function SignOutButton() {
  return (
    <button
      data-testid="sign-out"
      aria-label="Sign out"
      title="Sign out"
      className="inline-flex items-center gap-1.5 rounded-full border border-ink-600
                 px-2 py-0.5 text-2xs font-medium text-ink-300 hover:bg-ink-700
                 hover:text-ink-100"
      onClick={async () => {
        try {
          const dep = await api.getSSODeployment();
          let local = false;
          try {
            local = isLocalAdminSession(await getSsoSession(dep.org));
          } catch {
            // No live session / cannot determine — fall through to SSO logout.
          }
          if (local) {
            await localLogout();
          } else {
            await ssoLogout(dep.org);
          }
        } catch {
          // No enterprise / no SSO session — nothing to revoke.
        }
        await gatewaySessionLogout();
        clearSecret();
        window.location.reload();
      }}
    >
      <LogOut size={13} aria-hidden />
      <span className="hidden sm:inline">Sign out</span>
    </button>
  );
}

// TopBarIdentity mirrors the sidebar's SignedInIdentity in the shared page
// header: WHO the operator is signed in as and their effective RBAC role. It
// renders ONLY when a live SSO / built-in-admin session resolves (an enterprise
// binary, signed in). On a community/OSS binary or a gateway-secret-only
// operator the whoami 403s, so nothing renders — no layout shift, no error. It
// reuses the SAME data path (useEffectiveRole → getSsoSession) and role helpers
// (roleLabel / isAdminRole) as the sidebar so the two can never disagree.
function TopBarIdentity() {
  const access = useEffectiveRole();
  if (access.loading || !access.hasSession) {
    return null;
  }
  const sess = access.session.data;
  if (!sess) {
    return null;
  }
  const identity = sess.email?.trim() || sess.subject?.trim() || "Signed in";
  const role = badgeRole(sess) ?? access.role;
  const admin = isAdminRole(role);
  return (
    <div className="hidden min-w-0 items-center gap-2 sm:flex" title={identity}>
      <span
        data-testid="topbar-identity"
        className="max-w-[16rem] truncate text-xs text-ink-300"
      >
        {identity}
      </span>
      <span
        data-testid="topbar-role"
        className={clsx(
          "inline-flex items-center rounded-full px-1.5 py-0.5 text-2xs font-medium uppercase tracking-wide",
          admin ? "bg-accent-subtle text-link" : "bg-ink-700 text-ink-200",
        )}
      >
        {roleLabel(role)}
      </span>
    </div>
  );
}
