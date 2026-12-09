import type { AwsIssue, AwsIssueDetail, AwsIssueReport, AwsIssueReportRow, AwsIssuesPage } from "@/lib/api";

// Issues built in code for the page tests: the queue of the 21 and 21b
// designs, the issue of 21d, and the report of 21c.

export const PROD = "111122223333";
export const DATA = "444455556666";

export function issue(overrides: Partial<AwsIssue> = {}): AwsIssue {
  return {
    id: "iss-1",
    rule: "eks_public_endpoint",
    kind: "security",
    severity: "medium",
    tier: "worth_a_look",
    account: PROD,
    region: "eu-west-1",
    owner: "arn:aws:eks:eu-west-1:111122223333:cluster/prod-eks",
    title: "Cluster API for prod-eks is open to the internet",
    state: "open",
    confirm: "confirmed",
    since_known: false,
    first_seen: "2026-11-24T09:00:00Z",
    opened_at: "2026-11-24T09:00:00Z",
    version: 3,
    updated_at: "2026-11-25T14:12:00Z",
    evidence: [
      { text: "Endpoint is open to 0.0.0.0/0", status: "proven", source: "EKS cluster settings" },
      { text: "Those roles may access S3 and RDS", status: "assumed", reason: "From their policies, not seen in use" },
      { text: "AWS Health", status: "not_read", reason: "Needs a support plan" },
    ],
    steps: [
      {
        text: "Limit the public endpoint to your addresses",
        command: "aws eks update-cluster-config --name 'prod-eks' \\\n  --resources-vpc-config publicAccessCidrs=203.0.113.0/24",
      },
      { text: "Or make the endpoint private", console: "EKS › Clusters › prod-eks › Networking › Manage endpoint access" },
    ],
    cause: { status: "start_unknown" },
    ...overrides,
  };
}

export function openIssues(): AwsIssue[] {
  return [
    issue({
      id: "iss-crit",
      severity: "critical",
      tier: "act_now",
      title: "Attack sequence detected on cluster ci-eks",
      account: DATA,
      since_known: true,
      since: "2026-11-25T13:02:00Z",
      cause: { status: "found", text: "Runner image updated", actor: "ci-deployer", at: "2026-11-25T11:02:00Z" },
    }),
    issue({ id: "iss-high", severity: "high", tier: "act_now", title: "checkout-web target group has no healthy targets", state: "acknowledged" }),
    issue(),
  ];
}

export function rejectedIssues(): AwsIssue[] {
  return [
    issue({
      id: "iss-rej-1",
      severity: "high",
      state: "rejected",
      owner: "arn:aws:s3:::northwind-public-assets",
      region: undefined,
      title: "Bucket northwind-public-assets is public",
      rejection: { reason: "Static website assets, public on purpose", by: "admin@local", at: "2026-11-18T10:00:00Z" },
    }),
    issue({
      id: "iss-rej-2",
      state: "rejected",
      account: DATA,
      title: "Cluster API for data-eks is open to the internet",
      rejection: {
        reason: "<b>Access</b> limited by the VPN allowlist at the company edge, which every engineer has to pass through first",
        by: "admin@local",
        at: "2026-11-21T10:00:00Z",
        review_on: "2027-01-15",
      },
    }),
  ];
}

export function issuesPage(overrides: Partial<AwsIssuesPage> = {}): AwsIssuesPage {
  return {
    enabled: true,
    summary: { open: 7, critical: 1, high: 2, worth_a_look: 4, accounts_read: 4, accounts_total: 4, rejected_count: 3 },
    warning: { not_read: 3 },
    items: openIssues(),
    rejected_count: 3,
    not_assessed: [],
    total: (overrides.items ?? openIssues()).length,
    ...overrides,
  };
}

export function issueDetail(overrides: Partial<AwsIssue> = {}, rest: Partial<AwsIssueDetail> = {}): AwsIssueDetail {
  const i = issue(overrides);
  return {
    issue: i,
    events: [
      { issue_id: i.id, seq: 1, at: "2026-11-24T09:00:00Z", kind: "opened", actor: "evaluator", detail: "existed when first read" },
      { issue_id: i.id, seq: 2, at: "2026-11-25T14:12:00Z", kind: "reread", actor: "evaluator", detail: "still open" },
    ],
    impact: { account: i.account, region: i.region, owner: i.owner, group_id: i.group_id },
    ...rest,
  };
}

function row(i: AwsIssue): AwsIssueReportRow {
  return {
    id: i.id,
    severity: i.severity,
    kind: i.kind,
    title: i.title,
    account: i.account,
    region: i.region,
    owner: i.owner,
    state: i.state,
    confirm: i.confirm,
    since_text: "existed when first read",
    steps: i.state === "rejected" ? undefined : i.steps,
    rejection: i.rejection,
  };
}

export function issuesReport(overrides: Partial<AwsIssueReport> = {}): AwsIssueReport {
  const open = openIssues();
  return {
    filters: {},
    as_of: "2026-11-25T14:15:00Z",
    summary: { open: 7, critical: 1, high: 2, worth_a_look: 4, accounts_read: 4, accounts_total: 4, rejected_count: 3 },
    warning: { not_read: 1 },
    not_read: [
      { source: "lambda", operation: "GetFunctionUrlConfig", outcome: "not_read", reason: "denied", accounts: [PROD, DATA], seen: 28, total: 35, title: "Function URL auth" },
    ],
    sections: {
      act_now: open.filter((i) => i.tier === "act_now").map(row),
      worth_a_look: open.filter((i) => i.tier === "worth_a_look").map(row),
      rejected: rejectedIssues().map(row),
    },
    rows: 5,
    included: 5,
    capped: false,
    ...overrides,
  };
}
