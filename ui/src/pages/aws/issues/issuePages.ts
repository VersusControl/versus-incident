import type { AwsIssuesPage } from "@/lib/api";

// Whether the minute's read of page 1 saw it change: its rows, or the
// counts it carries.

/**
 * Whether a fresh read of page 1 lists the same rows as page 1 as it was
 * when the reader left it: the same issues, in the same order, at the same
 * versions. On a later page the queue never changes rows on a refresh; a
 * difference only offers Show latest.
 */
export function sameRows(loaded: AwsIssuesPage | undefined, fresh: AwsIssuesPage): boolean {
  const a = loaded?.items ?? [];
  const b = fresh.items ?? [];
  return a.length === b.length && a.every((x, i) => x.id === b[i].id && x.version === b[i].version);
}

/**
 * Whether a fresh read of page 1 carries the same counts as page 1 as it
 * was when the reader left it. An issue that opens or rises into a later
 * page leaves page 1's rows alone but moves these counts. On the Rejected
 * tab only the rejected count is the tab's own.
 */
export function sameCounts(loaded: AwsIssuesPage | undefined, fresh: AwsIssuesPage, tab: "open" | "rejected"): boolean {
  const rejected = (p: AwsIssuesPage | undefined) => p?.rejected_count ?? p?.summary?.rejected_count;
  if (rejected(loaded) !== rejected(fresh)) return false;
  if (tab === "rejected") return true;
  const a = loaded?.summary;
  const b = fresh.summary;
  return (["open", "critical", "high", "worth_a_look"] as const).every((k) => a?.[k] === b?.[k]);
}
