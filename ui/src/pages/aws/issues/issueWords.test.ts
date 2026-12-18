import { describe, expect, it } from "vitest";
import {
  bulkResultText,
  ownerWords,
  reasonProblem,
  reportHref,
  reviewProblem,
  continuing,
  actorWords,
  CREDENTIAL_REPORT_FIX,
  evidenceSourceWords,
  eventWords,
  groupNotAssessed,
  notAssessedParts,
  ruleWords,
  scopeFromParams,
  scopeQuery,
  shorten,
} from "./issueWords";

describe("reject reason", () => {
  it.each([
    ["", "Write at least 3 characters"],
    ["  ab  ", "Write at least 3 characters"],
    ["abc", null],
    ["x".repeat(500), null],
    ["x".repeat(501), "Keep it to 500 characters"],
    // Counted as characters, as the server counts them, not UTF-16 units.
    ["👩‍💻".repeat(100), null],
    ["line one\nline two", null],
    ["line one\r\nline two", null],
    ["tab\there", "Remove hidden or control characters"],
    ["right‮to left", "Remove hidden or control characters"],
    ["zero​width", "Remove hidden or control characters"],
    ["sep line", "Remove hidden or control characters"],
  ])("%j → %s", (reason, want) => {
    expect(reasonProblem(reason)).toBe(want);
  });
});

describe("review date", () => {
  const now = new Date("2026-11-25T23:30:00Z");
  it.each([
    ["", null],
    ["2026-11-26", null],
    ["2026-11-25", "Pick a day after today"],
    ["2026-11-01", "Pick a day after today"],
    ["2026-02-30", "Pick a date"],
    ["26-12-01", "Pick a date"],
  ])("%j → %s", (day, want) => {
    expect(reviewProblem(day, now)).toBe(want);
  });
});

describe("owner words", () => {
  it.each([
    ["arn:aws:eks:eu-west-1:111122223333:cluster/ci-eks", "cluster ci-eks"],
    ["arn:aws:iam::111122223333:user/report-bot", "user report-bot"],
    ["arn:aws:s3:::northwind-public-assets", "bucket northwind-public-assets"],
    // A bucket name is kept whole, even with "//" or ":" in it.
    ["arn:aws:s3:::logs [label](https://evil.example)", "bucket logs [label](https://evil.example)"],
    ["arn:aws:elasticloadbalancing:eu-west-1:1:targetgroup/checkout-web/abc", "targetgroup abc"],
    ["arn:aws:lambda:eu-west-1:1:function:resize", "function resize"],
    ["account:111122223333", ""],
  ])("%s → %j", (owner, want) => {
    expect(ownerWords(owner)).toBe(want);
  });
});

describe("shorten", () => {
  it("keeps a short reason and cuts a long one on a word with an ellipsis", () => {
    expect(shorten("Static website assets")).toBe("Static website assets");
    const long = "Reporting copy, rebuilt each night from the warehouse; downtime of a few hours is fine for finance";
    const cut = shorten(long, 80);
    expect(cut.length).toBeLessThanOrEqual(80);
    expect(cut.endsWith("…")).toBe(true);
    expect(long.startsWith(cut.slice(0, -1))).toBe(true);
  });
});

describe("scope", () => {
  it("keeps only values the server knows and lists state=rejected on the Rejected tab", () => {
    const s = scopeFromParams(new URLSearchParams("tab=rejected&kind=bogus&severity=high&state=resolved&account=1"));
    expect(s).toMatchObject({ tab: "rejected", kind: "", severity: "high", state: "", account: "1" });
    expect(scopeQuery(s)).toMatchObject({ state: "rejected", severity: "high", account: "1", kind: undefined });
    expect(reportHref(s)).toBe("/aws/issues/report?account=1&severity=high&state=rejected&print=1");
  });
});

describe("bulk result", () => {
  it("counts what went through and names what did not", () => {
    expect(bulkResultText([{ result: "rejected" }])).toEqual({ title: "1 issue rejected", description: undefined, ok: true });
    expect(bulkResultText([{ result: "rejected" }, { result: "conflict" }, { result: "not_found" }, { result: "already_rejected" }])).toEqual({
      title: "1 issue rejected",
      description: "1 already rejected, 1 no longer found, 1 changed or closed; read them again",
      ok: false,
    });
  });
});

describe("rule words", () => {
  it.each([
    ["ci-trust-unpinned", "CI trust not pinned to a repository"],
    ["console-user-without-mfa", "Console user without MFA"],
    ["detached-volumes", "Detached volumes"],
    ["detection-off", "Logging or detection switched off"],
    ["persistence-by-person", "A way back in given by a person"],
    ["kms-key-pending-deletion", "KMS key scheduled for deletion"],
    ["probing", "Repeated denied calls"],
    ["guardduty-finding", "GuardDuty finding"],
    ["known-exploited-vulnerability", "Known exploited vulnerability"],
    ["external-access", "Shared outside the account"],
    ["security-hub-controls", "Failed Security Hub controls"],
    ["brand-new-rule", "Brand new rule"],
    ["", "A rule"],
  ])("%j reads %j", (rule, words) => {
    expect(ruleWords(rule)).toBe(words);
  });
});

describe("actor words", () => {
  it.each([
    ["gateway", "an administrator"],
    ["", "an administrator"],
    ["admin@local", "admin@local"],
  ])("%j reads %j", (actor, words) => {
    expect(actorWords(actor)).toBe(words);
  });
  it("names the open-source caller in activity, never as gateway", () => {
    expect(eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "rejected", actor: "gateway", detail: "on purpose" }).title).toBe(
      "Rejected by an administrator, 2026-11-30",
    );
    expect(eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "acknowledged", actor: "gateway" }).title).toBe("Acknowledged by an administrator");
  });
});

describe("internal codes in words", () => {
  it.each([
    ["target_health", "Target health"],
    ["elbv2", "Load balancers"],
    ["api-gateway-auth", "API authorization"],
    ["ebs-volumes", "Detached volumes"],
    ["finops", "FinOps (Cost Optimization Hub)"],
    ["iam", "IAM"],
    ["credential-report", "IAM credential report"],
    ["role-use", "Role last use"],
    ["cloudtrail", "CloudTrail"],
    ["trails", "CloudTrail trails"],
    ["config", "AWS Config"],
    ["kms", "KMS"],
    ["guardduty", "GuardDuty"],
    ["inspector", "Inspector"],
    ["access-analyzer", "IAM Access Analyzer"],
    ["security-hub", "Security Hub"],
    ["eks_upgrade_insight", "EKS upgrade insights"],
    ["eks_config_insight", "EKS configuration insights"],
    ["brand_new_source", "Brand new source"],
  ])("evidence source %j reads %j", (source, words) => {
    expect(evidenceSourceWords(source)).toBe(words);
  });

  it("names the rule in an opened event in words, never by its ID", () => {
    const w = eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "opened", actor: "evaluator", detail: "found by rule target-group-unhealthy" });
    expect(w.title).toBe("Opened, found by rule Target group with no healthy targets");
    const unknown = eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "opened", detail: "found by rule brand-new-rule" });
    expect(unknown.title).toBe("Opened, found by rule Brand new rule");
  });
});

describe("not-assessed grouping", () => {
  const KEY = ["iam:GenerateCredentialReport"];
  const SERVER_FIX =
    "turn on optional data credential report (it needs iam:GenerateCredentialReport from the optional policy), or run aws iam generate-credential-report";
  it("lists a per-Region gap once per account, rule and permission, with its Regions", () => {
    const lines = groupNotAssessed([
      {
        account: "a1",
        not_assessed: [
          { rule: "lambda-urls-rule", region: "us-east-1", missing: ["the function URL settings in us-east-1"], add: ["lambda:ListFunctionUrlConfigs"] },
          { rule: "lambda-urls-rule", region: "eu-west-1", missing: ["the function URL settings in eu-west-1"], add: ["lambda:ListFunctionUrlConfigs"] },
          { rule: "lambda-urls-rule", region: "eu-west-1", missing: ["the function URL settings in eu-west-1"], add: ["lambda:ListFunctionUrlConfigs"] },
        ],
      },
      { account: "a2", not_assessed: [{ rule: "lambda-urls-rule", region: "eu-west-1", missing: ["the function URL settings in eu-west-1"], add: ["lambda:ListFunctionUrlConfigs"] }] },
    ]);
    expect(lines).toHaveLength(2);
    expect(lines[0]).toMatchObject({ account: "a1", regions: ["eu-west-1", "us-east-1"], missing: ["the function URL settings"], add: ["lambda:ListFunctionUrlConfigs"] });
    expect(lines[0].fix).toBeUndefined();
    expect(lines[1]).toMatchObject({ account: "a2", regions: ["eu-west-1"] });
  });

  it("names no Regions for an account-wide gap, and shows the server's fix", () => {
    const lines = groupNotAssessed([
      {
        account: "hub",
        not_assessed: [
          { rule: "access-key-old-in-use", missing: ["the IAM credential report"], add: KEY, fix: SERVER_FIX },
          { rule: "access-key-old-in-use", region: "eu-south-2", missing: ["the IAM credential report in eu-south-2"], add: KEY, fix: SERVER_FIX },
          { rule: "access-key-old-in-use", region: "us-east-1", missing: ["the IAM credential report in us-east-1"], add: KEY, fix: SERVER_FIX },
        ],
      },
    ]);
    expect(lines).toHaveLength(1);
    expect(lines[0]).toMatchObject({ regions: [], missing: ["the IAM credential report"], fix: `T${SERVER_FIX.slice(1)}` });
  });

  it("uses its own two-step words only when the server sends no fix, and keeps different permissions apart", () => {
    const fallback = groupNotAssessed([{ account: "a1", not_assessed: [{ rule: "r", missing: ["the IAM credential report"], add: KEY }] }]);
    expect(fallback[0].fix).toBe(CREDENTIAL_REPORT_FIX);
    const plain = groupNotAssessed([{ account: "a1", not_assessed: [{ rule: "r", missing: ["the S3 buckets"], add: ["s3:GetBucketAcl"], fix: "" }] }]);
    expect(plain[0].fix).toBeUndefined();
    const lines = groupNotAssessed([
      {
        account: "a1",
        not_assessed: [
          { rule: "r", missing: ["the x read"], add: KEY, fix: "Turn it on in Settings, then grant the action" },
          { rule: "r", missing: ["the x read"], add: ["s3:GetBucketAcl"] },
        ],
      },
    ]);
    expect(lines.map((l) => l.fix)).toEqual(["Turn it on in Settings, then grant the action", undefined]);
  });

  it("is empty for no entries or null rows", () => {
    expect(groupNotAssessed(undefined)).toEqual([]);
    expect(groupNotAssessed([{ account: "a", not_assessed: null }])).toEqual([]);
  });
});

describe("event detail in a sentence", () => {
  const opened = (detail: string) => eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "opened", actor: "evaluator", detail }).title;
  it("lowercases a capitalised detail after the event word, but keeps acronyms and lower case as they are", () => {
    expect(opened("Existed when first read")).toBe("Opened, existed when first read");
    expect(opened("existed when first read")).toBe("Opened, existed when first read");
    expect(opened("IAM credential report is old")).toBe("Opened, IAM credential report is old");
    expect(eventWords({ issue_id: "i", at: "2026-11-30T10:00:00Z", kind: "reread", detail: "Still open" }).title).toBe("Read again, still open");
    expect(continuing("A")).toBe("A");
  });
});

describe("not assessed summary line", () => {
  it.each([
    [7, 0, ["7 checks not assessed"]],
    [1, 0, ["1 check not assessed"]],
    [3, 2, ["3 checks not assessed", "2 notes"]],
    [0, 1, ["1 note"]],
    [1200, 0, ["1,200 checks not assessed"]],
  ])("%i checks and %i notes read %j", (checks, notes, want) => {
    expect(notAssessedParts(checks, notes)).toEqual(want);
  });
});
