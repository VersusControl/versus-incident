import { useQuery, type QueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { isForbidden, useAccess } from "@/lib/access";

/**
 * Whether the AWS connector is on and has an account, read the way
 * Overview, Issues and Coverage decide it: the unscoped coverage answer's
 * `enabled` and `summary.accounts_total`. Pages whose own answer carries no
 * such flag wait on this before reading their data.
 *
 * - "loading": not known yet; the page shows its skeleton.
 * - "off": the connector is off.
 * - "no-accounts": on, with no account connected.
 * - "on": on, with accounts; also when there is no answer because the read
 *   failed or was skipped, so the page's own read runs and shows its own
 *   error or access notice.
 */
export type AwsConnectorState = "loading" | "off" | "no-accounts" | "on";

/**
 * How a page uses the check: "check" reads coverage, "wait" holds the page
 * until the caller's access is known, "skip" leaves the page to its own read.
 */
export type ConnectorCheck = "check" | "wait" | "skip";

/** Every coverage answer, scoped or not; see `invalidateAwsAccountViews`. */
const COVERAGE_KEY = ["aws-coverage"] as const;

export function useAwsConnector(mode: ConnectorCheck = "check"): AwsConnectorState {
  // Shares its cache with the coverage card on Settings. A failed read is
  // not retried and a refusal is not read again on focus: the page's own
  // read takes over and names the problem.
  const coverage = useQuery({
    queryKey: [...COVERAGE_KEY, "", ""],
    queryFn: () => api.awsCoverage(),
    enabled: mode === "check",
    retry: false,
    refetchOnWindowFocus: (query) => !isForbidden(query.state.error),
  });
  if (mode === "skip") return "on";
  if (mode === "wait") return "loading";
  // The last answer decides, even when a later refetch failed.
  const data = coverage.data;
  if (data) {
    if (!data.enabled) return "off";
    if (data.summary.accounts_total === 0) return "no-accounts";
    return "on";
  }
  if (coverage.isError) return "on";
  return "loading";
}

/**
 * The check for the cost pages. Coverage is an infrastructure read: a role
 * that only reads cost is refused it (and each refusal is audited), so for
 * that role the page relies on its own cost read and its own notices.
 */
export function useAwsConnectorForCost(): AwsConnectorState {
  const access = useAccess();
  return useAwsConnector(!access.ready ? "wait" : access.can("infrastructure") ? "check" : "skip");
}

/**
 * Accounts changed: every page reads coverage (connector off, no account)
 * and the account list its scope bar offers (`useAwsAccounts`) again.
 */
export async function invalidateAwsAccountViews(qc: QueryClient): Promise<void> {
  await Promise.all([qc.invalidateQueries({ queryKey: COVERAGE_KEY }), qc.invalidateQueries({ queryKey: ["aws-settings"] })]);
}
