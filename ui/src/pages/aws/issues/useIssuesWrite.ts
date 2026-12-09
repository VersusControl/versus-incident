import { useAccess } from "@/lib/access";

/** The permission that acknowledges, rejects and reopens issues. */
export const ISSUES_WRITE = "infrastructure:issues:write";

/**
 * Whether to offer Acknowledge, Reject and Reopen. A session that lists no
 * permissions (open source, gateway secret) hides nothing; the server
 * still decides every write.
 */
export function useIssuesWrite(): boolean {
  const access = useAccess();
  if (!access.ready) return false;
  return access.permissions === null || access.permissions.includes(ISSUES_WRITE);
}
