import { format } from "date-fns";
import {
  ApiError,
  type AwsIssue,
  type AwsIssueCause,
  type AwsIssueEvent,
  type AwsIssueNotAssessed,
  type AwsIssueState,
  type AwsIssuesQuery,
} from "@/lib/api";
import { fmtNumber, humanise, sourceWords, type IssueSeverity } from "@/lib/awsEstate";

// The Issues pages' wording and filter rules, kept apart from the markup so
// tests can hold them to the server's limits. Every user-written string
// (reasons, actors, event details) is returned as plain text for React to
// escape; nothing here builds markup.

export const REASON_MIN = 3;
export const REASON_MAX = 500;

export const STATE_LABEL: Record<AwsIssueState, string> = {
  open: "Open",
  acknowledged: "Acknowledged",
  regressed: "Came back",
  rejected: "Rejected",
  resolved: "Resolved",
};

export const KIND_OPTIONS = [
  { value: "", label: "All" },
  { value: "reliability", label: "Reliability" },
  { value: "security", label: "Security" },
] as const;

export const SEVERITY_OPTIONS = [
  { value: "", label: "All" },
  { value: "critical", label: "Critical" },
  { value: "high", label: "High" },
  { value: "medium", label: "Medium" },
  { value: "low", label: "Low" },
];

/** The State filter on the Open tab: the three open states. */
export const OPEN_STATE_OPTIONS = [
  { value: "", label: "All" },
  { value: "open", label: "Open" },
  { value: "acknowledged", label: "Acknowledged" },
  { value: "regressed", label: "Came back" },
];

/** The longest search the server takes. */
export const SEARCH_MAX = 128;

export const TIER_LABEL: Record<string, string> = { act_now: "Act now", worth_a_look: "Worth a look" };

/** The scope and filters both tabs and the report share, read from the URL. */
export interface IssuesScope {
  tab: "open" | "rejected";
  account: string;
  region: string;
  kind: string;
  severity: string;
  /** The State filter on the Open tab; ignored on Rejected. */
  state: string;
  group: string;
  tier: string;
  /** Search text the server matches on title, owner ARN and account name. */
  q: string;
  /** One resource, by its whole ARN: the Resources page's "View all". */
  owner: string;
}

const pick = (v: string | null, allowed: readonly string[]) => (v && allowed.includes(v) ? v : "");

export function scopeFromParams(params: URLSearchParams): IssuesScope {
  const tab = params.get("tab") === "rejected" ? "rejected" : "open";
  return {
    tab,
    account: params.get("account") ?? "",
    region: params.get("region") ?? "",
    kind: pick(params.get("kind"), ["reliability", "security"]),
    severity: pick(params.get("severity"), ["critical", "high", "medium", "low"]),
    state: pick(params.get("state"), ["open", "acknowledged", "regressed"]),
    group: params.get("group") ?? "",
    tier: pick(params.get("tier"), ["act_now", "worth_a_look"]),
    q: (params.get("q") ?? "").slice(0, SEARCH_MAX),
    owner: params.get("owner") ?? "",
  };
}

/** The server query of a scope: the Rejected tab lists state=rejected. */
export function scopeQuery(s: IssuesScope): AwsIssuesQuery {
  return {
    account: s.account || undefined,
    region: s.region || undefined,
    kind: s.kind || undefined,
    severity: s.severity || undefined,
    group: s.group || undefined,
    tier: s.tier || undefined,
    state: s.tab === "rejected" ? "rejected" : s.state || undefined,
    q: s.q.trim() || undefined,
    owner: s.owner || undefined,
  };
}

/** The report's URL for a scope: the same filters, with print=1. */
export function reportHref(s: IssuesScope): string {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(scopeQuery(s))) if (v) p.set(k, v);
  p.set("print", "1");
  return `/aws/issues/report?${p.toString()}`;
}

/**
 * The resource an owner ARN names, in words: "cluster ci-eks", "user
 * report-bot". An owner that is not an ARN (a key naming the account) has
 * no place of its own, so it reads as nothing.
 */
export function ownerWords(owner: string): string {
  if (!owner.startsWith("arn:")) return "";
  const parts = owner.split(":");
  if (parts.length < 6) return "";
  const service = parts[2];
  const resource = parts.slice(5).join(":");
  const cut = resource.search(/[/:]/);
  // A bucket ARN's resource is the bucket name itself, kept whole (it may hold "/" or ":").
  if (service === "s3") return `bucket ${resource}`;
  if (cut < 0) return resource;
  const type = resource.slice(0, cut).replace(/[-_]/g, " ");
  const name = resource.slice(cut + 1).split(/[/:]/).pop() ?? "";
  return name ? `${type} ${name}` : type;
}

/** "HH:mm" for today, else "yyyy-MM-dd". */
export function whenWords(iso: string | undefined, now: Date = new Date()): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toDateString() === now.toDateString() ? format(d, "HH:mm") : format(d, "yyyy-MM-dd");
}

/** The UTC day of a server time: "2026-11-25". */
export function dayOf(iso: string | undefined): string {
  return iso && /^\d{4}-\d{2}-\d{2}/.test(iso) ? iso.slice(0, 10) : "";
}

/** Where an issue is, as the server words it, falling back to the owner ARN's words and the known account names. */
export function placeOf(
  issue: Pick<AwsIssue, "account" | "region" | "owner" | "where" | "account_name">,
  accountName: (id: string) => string,
): string[] {
  return [issue.account_name || accountName(issue.account), issue.region ?? "", issue.where || ownerWords(issue.owner)];
}

/** ["prod", "eu-west-1", "cluster ci-eks", "since 13:02"]: where, and since when if known, each part drawn apart. */
export function whereParts(issue: AwsIssue, accountName: (id: string) => string, opts: { firstRead?: boolean } = {}): string[] {
  const since = issue.since_known && issue.since ? `since ${whenWords(issue.since)}` : opts.firstRead ? "existed when first read" : "";
  return [...placeOf(issue, accountName), since].filter(Boolean);
}

/** A reason cut to `max` characters on a word boundary, with an ellipsis. */
export function shorten(text: string, max = 80): string {
  const flat = text.replace(/\s+/g, " ").trim();
  if (flat.length <= max) return flat;
  const cut = flat.slice(0, max - 1);
  const space = cut.lastIndexOf(" ");
  return `${(space > max / 2 ? cut.slice(0, space) : cut).trimEnd()}…`;
}

/** The parts of a Rejected row's muted line: where, who, when and the reason, shortened. */
export function rejectedParts(issue: AwsIssue, accountName: (id: string) => string): string[] {
  const r = issue.rejection;
  const parts = placeOf(issue, accountName);
  if (r) parts.push(`rejected by ${actorWords(r.by)}`, dayOf(r.at), shorten(r.reason));
  return parts.filter(Boolean);
}

/** Characters as the server counts them: code points, around trimmed space. */
export function reasonLength(reason: string): number {
  return [...reason.replace(/\r\n/g, "\n").trim()].length;
}

/**
 * Why a reason would be refused, or null when the server accepts its
 * length and characters: 3 to 500 characters of plain text, no control or
 * hidden format characters, newlines allowed.
 */
export function reasonProblem(reason: string): string | null {
  const n = reasonLength(reason);
  if (n < REASON_MIN) return `Write at least ${REASON_MIN} characters`;
  if (n > REASON_MAX) return `Keep it to ${REASON_MAX} characters`;
  // As the server: no control, format or line/paragraph-separator character in
  // any line, except the zero-width joiner emoji are made of.
  const lines = reason.replace(/\r\n/g, "\n").replace(/\u200d/g, "").split("\n");
  if (lines.some((line) => /[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u.test(line))) {
    return "Remove hidden or control characters";
  }
  return null;
}

/** Today's day in UTC, "YYYY-MM-DD"; the server checks the review date against it. */
export function utcToday(now: Date = new Date()): string {
  return now.toISOString().slice(0, 10);
}

/** The first day a review date may take: tomorrow in UTC. */
export function firstReviewDay(now: Date = new Date()): string {
  return new Date(now.getTime() + 86_400_000).toISOString().slice(0, 10);
}

/** Why a review date would be refused, or null: empty, or a real day after today (UTC). */
export function reviewProblem(day: string, now: Date = new Date()): string | null {
  if (day === "") return null;
  const d = new Date(`${day}T00:00:00Z`);
  if (!/^\d{4}-\d{2}-\d{2}$/.test(day) || Number.isNaN(d.getTime()) || d.toISOString().slice(0, 10) !== day) return "Pick a date";
  if (day <= utcToday(now)) return "Pick a day after today";
  return null;
}

/** What the issue page says when no likely cause was found. */
export function causeEmptyText(cause: AwsIssueCause | undefined): string {
  switch (cause?.status) {
    case "none":
      return "No change was found before it started.";
    case "start_unknown":
      return "It existed when first read, so there is no start to look before.";
    case "incomplete":
      return "The change history was not read in full, so a cause can't be ruled out.";
    default:
      return "Not looked up yet.";
  }
}

export function causeFound(cause: AwsIssueCause | undefined): cause is AwsIssueCause & { text: string } {
  return cause?.status === "found" && Boolean(cause.text);
}

/** One activity entry in words: the headline, and the detail (plain text) under it. */
/**
 * A server detail that continues a sentence after "Opened, ": its first
 * word loses its capital ("Existed when first read" reads "existed when
 * first read"), unless it is an acronym or a name such as "IAM".
 */
export function continuing(detail: string): string {
  return /^[A-Z][a-z]/.test(detail) ? detail.charAt(0).toLowerCase() + detail.slice(1) : detail;
}

export function eventWords(e: AwsIssueEvent): { title: string; detail?: string } {
  const by = e.actor && e.actor !== "evaluator" ? actorWords(e.actor) : "";
  const day = dayOf(e.at);
  const detail = e.detail?.trim() ? ruleIdsInWords(e.detail.trim()) : undefined;
  switch (e.kind) {
    case "opened":
      return { title: detail ? `Opened, ${continuing(detail)}` : "Opened" };
    case "acknowledged":
      return { title: by ? `Acknowledged by ${by}` : "Acknowledged" };
    case "rejected":
      return { title: by ? `Rejected by ${by}, ${day}` : `Rejected, ${day}`, detail };
    case "reopened":
      return { title: by ? `Reopened by ${by}` : "Reopened", detail };
    case "resolved":
      return { title: "Resolved", detail };
    case "regressed":
      return { title: "Came back", detail };
    case "alerted":
      return { title: "Alert sent", detail };
    case "alert_given_up":
      return { title: "Alert not sent", detail };
    case "reread":
      return { title: detail ? `Read again, ${continuing(detail)}` : "Read again" };
    default:
      return { title: e.kind.replace(/_/g, " "), detail };
  }
}

/** Severity as a word, so it still reads in grey. */
export const SEVERITY_WORD: Record<IssueSeverity, string> = { critical: "Critical", high: "High", medium: "Medium", low: "Low" };

/** "N issues rejected", and what did not go through, from a bulk reject's results. */
export function bulkResultText(results: Array<{ result: string }>): { title: string; description?: string; ok: boolean } {
  const count = (r: string) => results.filter((x) => x.result === r).length;
  const done = count("rejected");
  const already = count("already_rejected");
  const gone = count("not_found");
  const changed = results.length - done - already - gone;
  const rest = [
    already && `${already} already rejected`,
    gone && `${gone} no longer found`,
    changed && `${changed} changed or closed; read them again`,
  ].filter(Boolean);
  return {
    title: done === 1 ? "1 issue rejected" : `${done} issues rejected`,
    description: rest.length ? rest.join(", ") : undefined,
    ok: rest.length === 0,
  };
}

/**
 * A write the server refused because the issue is no longer as the page
 * shows it (changed, not open, already rejected, gone): the page reads the
 * issue again so it shows the current state.
 */
export function staleWrite(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 409 || error.status === 404);
}

/** The server refused a filter value: kind, severity, state, group or the like. */
export function invalidFilter(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && (error.body as { code?: unknown } | undefined)?.code === "invalid_filter";
}

/** The server refused the owner filter alone (no such ARN form, too long): drop it and keep the rest. */
export function invalidOwner(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && (error.body as { code?: unknown } | undefined)?.code === "invalid_owner";
}

/** A resource's short ID from its ARN: "payments-api" from "…:service/prod/payments-api". */
export function ownerShortId(owner: string): string {
  if (!owner.startsWith("arn:")) return owner;
  const resource = owner.split(":").slice(5).join(":");
  const tail = resource.split(/[/:]/).filter(Boolean).pop();
  return tail || resource || owner;
}

/** A cursor the server no longer takes for this list: start again from page 1. */
export function invalidCursor(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && (error.body as { code?: unknown } | undefined)?.code === "invalid_cursor";
}

/** Rule IDs in words, where the ID alone reads badly ("ci-trust-unpinned"). */
const RULE_WORDS: Record<string, string> = {
  "access-key-old-in-use": "Old access key still in use",
  "root-access-key-or-use": "Root access key or root use",
  "console-user-without-mfa": "Console user without MFA",
  "role-trusts-unknown-account": "Role trusting an unknown account",
  "ci-trust-unpinned": "CI trust not pinned to a repository",
  "detached-volumes": "Detached volumes",
  "internet-path-sensitive-port": "Sensitive port reachable from the internet",
  "eks-endpoint-public": "Public EKS endpoint",
  "public-bucket": "Public bucket",
  "function-url-no-auth": "Function URL without auth",
  "api-no-auth": "API without auth",
  "public-snapshot-image": "Snapshot or image shared with everyone",
  "public-db-snapshot": "Database snapshot shared with everyone",
  "public-repository": "Public container repository",
  "target-group-unhealthy": "Target group with no healthy targets",
  "ecs-service-below-desired": "Service below its desired count",
  "rds-database-event": "Database event",
  "eks-insight-error": "EKS insight in error",
  "engine-version-end-of-support": "Engine version at end of support",
  "lambda-runtime-end-of-support": "Function runtime at end of support",
  "certificate-expiring": "Certificate expired or expiring",
  "quota-near-limit": "Quota close to its limit",
  "stack-failed": "Failed stack",
  "detection-off": "Logging or detection switched off",
  "persistence-by-person": "A way back in given by a person",
  "kms-key-pending-deletion": "KMS key scheduled for deletion",
  probing: "Repeated denied calls",
  "guardduty-finding": "GuardDuty finding",
  "known-exploited-vulnerability": "Known exploited vulnerability",
  "external-access": "Shared outside the account",
  "security-hub-controls": "Failed Security Hub controls",
};

/** A rule in plain words; an ID the page does not know is humanised, never blank. */
export function ruleWords(rule: string): string {
  return RULE_WORDS[rule] ?? (rule.trim() ? humanise(rule) : "A rule");
}

/**
 * Who did something, in words. The open-source gateway caller has no name of
 * its own: it reads "an administrator", never "gateway".
 */
export function actorWords(actor: string): string {
  const a = actor.trim();
  if (!a || a === "gateway") return "an administrator";
  return a;
}

/** "found by rule target-group-unhealthy" reads "found by rule Target group with no healthy targets". */
export function ruleIdsInWords(text: string): string {
  return text.replace(/\brule ([a-z0-9]+(?:-[a-z0-9]+)+)\b/g, (_, id: string) => `rule ${ruleWords(id)}`);
}

/** Evidence sources in words, where the shared source labels have none of their own. */
const EVIDENCE_SOURCE_WORDS: Record<string, string> = {
  target_health: "Target health",
  finops: "FinOps (Cost Optimization Hub)",
  iam: "IAM",
  cloudtrail: "CloudTrail",
  eks_upgrade_insight: "EKS upgrade insights",
  eks_config_insight: "EKS configuration insights",
};

/** An evidence item's source in words; never the raw key. */
export function evidenceSourceWords(source: string): string {
  const key = source.trim();
  if (!key) return "";
  return EVIDENCE_SOURCE_WORDS[key] ?? sourceWords(key);
}

/** The two steps that let the credential report be generated, as Settings says them. */
export const CREDENTIAL_REPORT_FIX =
  "Turn on optional data credential report (aws.optionalData.credentialReport) and grant iam:GenerateCredentialReport";

/** One line of the Not assessed list: a rule on one account, over the Regions it was not assessed in. */
export interface NotAssessedLine {
  account: string;
  rule: string;
  /** Empty when the gap is account-wide. */
  regions: string[];
  /** The inputs in the server's words ("the IAM credential report"), without the Region. */
  missing: string[];
  add: string[];
  /** What to do, when it is more than adding a permission. */
  fix?: string;
}

/**
 * The Not assessed rows grouped by account, rule and permission: an IAM gap
 * the server lists per Region is one line, with the Regions named once. A
 * gap the account has as a whole covers its Regions, so it names none.
 */
export function groupNotAssessed(entries: AwsIssueNotAssessed[] | undefined): NotAssessedLine[] {
  const lines = new Map<string, NotAssessedLine & { wide: boolean }>();
  for (const a of entries ?? []) {
    for (const row of a.not_assessed ?? []) {
      const add = [...(row.add ?? [])].sort();
      const suffix = row.region ? ` in ${row.region}` : "";
      // The server names each input as a noun phrase ending " in <region>"; the Region is listed once on the line instead.
      const missing = row.missing.map((m) => m.trim()).map((m) => (suffix && m.endsWith(suffix) ? m.slice(0, -suffix.length) : m));
      const key = [a.account, row.rule, add.join(","), [...missing].sort().join(",")].join("|");
      const line = lines.get(key) ?? { account: a.account, rule: row.rule, regions: [], missing, add, wide: false };
      if (!row.region) line.wide = true;
      else if (!line.regions.includes(row.region)) line.regions.push(row.region);
      const serverFix = row.fix?.trim();
      // The server's words come first; ours are only for a server that sends none.
      if (serverFix) line.fix = serverFix.charAt(0).toUpperCase() + serverFix.slice(1);
      else if (!line.fix && add.includes("iam:GenerateCredentialReport")) line.fix = CREDENTIAL_REPORT_FIX;
      lines.set(key, line);
    }
  }
  return [...lines.values()].map(({ wide, ...line }) => ({ ...line, regions: wide ? [] : [...line.regions].sort() }));
}

/** The collapsed not-assessed line's parts: "7 checks not assessed", and the rule notes after it. */
export function notAssessedParts(checks: number, notes: number): string[] {
  const parts: string[] = [];
  if (checks > 0) parts.push(`${fmtNumber(checks)} ${checks === 1 ? "check" : "checks"} not assessed`);
  if (notes > 0) parts.push(`${fmtNumber(notes)} ${notes === 1 ? "note" : "notes"}`);
  return parts;
}
