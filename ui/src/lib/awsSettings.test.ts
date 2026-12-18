import { afterEach, beforeEach, describe, expect, it } from "vitest";
import type { AwsAccount, AwsDraftService, AwsOptionalData, AwsSettings } from "@/lib/api";
import { ApiError, awsErrorFrom, awsErrorText, normalizeAwsSettings } from "@/lib/api";
import { disconnectedText, fmtClockOrDay, gapReasonText } from "@/lib/awsChanges";
import {
  AWS_SERVICE_CATALOG,
  AWS_SERVICE_TOTAL,
  accountRow,
  accountStatusWords,
  accountIdFromRoleArn,
  aiModelLine,
  answerWorstTone,
  assumeWords,
  awsSettingsAnswer,
  defaultAccountName,
  deniedFixes,
  deriveDraftCounts,
  gapWords,
  draftIsRunning,
  legendWords,
  notCheckedReason,
  optionalDataSummary,
  privacyLabel,
  regionLabel,
  roleNameFromArn,
  selfTestLine,
  serviceFixText,
  serviceLabel,
  serviceStatusLabel,
  serviceStatusText,
  syncProgress,
} from "@/lib/awsSettings";

const NOW = new Date("2026-11-04T14:21:00Z");
/** A time as the viewer reads it on the AWS pages: local clock, no zone suffix. */
const local = (iso: string) => fmtClockOrDay(iso, NOW.toISOString());

// Every field is set on purpose: no fixture is allowed to rely on a default
// that could hide a missing value on the real payload.
function account(overrides: Partial<AwsAccount> = {}): AwsAccount {
  return {
    account_id: "444455556666",
    display_name: "Staging",
    source: "wizard",
    status: "connected",
    checked_at: "2026-11-04T14:20:48Z",
    disconnected_since: null,
    error_code: null,
    services: {
      total: 24,
      readable: 19,
      not_used: 3,
      not_checked: 0,
    },
    regions: {
      selected: ["us-east-1", "eu-west-1", "ap-southeast-1"],
      enabled: 2,
      not_enabled: ["ap-southeast-1"],
    },
    api_use: { used_rps: 3, budget_rps: 4 },
    role_arn: "arn:aws:iam::444455556666:role/versus-reader",
    denied_services: ["elasticache"],
    not_on_plan_services: ["aws-health"],
    ...overrides,
  };
}

function healthy(name: string, id = "111122223333"): AwsAccount {
  return account({
    account_id: id,
    display_name: name,
    services: {
      total: 24,
      readable: 23,
      not_used: 1,
      not_checked: 0,
    },
    regions: { selected: ["us-east-1", "eu-west-1"], enabled: 2, not_enabled: [] },
    api_use: { used_rps: 3, budget_rps: 4 },
    denied_services: [],
    not_on_plan_services: [],
  });
}

function kinds(segments: Array<{ tone: string }>) {
  return segments.filter((s) => s.tone !== "plain").map((s) => s.tone);
}

describe("awsSettingsAnswer precedence", () => {
  it("stops at AWS off even when accounts look healthy", () => {
    const answer = awsSettingsAnswer(
      { enabled: false, accounts: [healthy("Production")] },
      NOW,
    );
    expect(answer.kind).toBe("off");
    expect(answer.blocked).toBe(true);
    expect(answer.segments).toEqual([
      { text: "AWS connector is off", tone: "critical" },
    ]);
  });

  it("reports no accounts without claiming anything is wrong", () => {
    const answer = awsSettingsAnswer({ enabled: true, accounts: [] }, NOW);
    expect(answer.kind).toBe("no-accounts");
    expect(answer.blocked).toBe(false);
    expect(answer.segments[0].text).toBe("No AWS accounts connected");
    expect(kinds(answer.segments)).toEqual(["warn"]);
  });

  it("puts disconnected ahead of denied and unenabled regions", () => {
    const answer = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [
          account({
            status: "disconnected",
            disconnected_since: "2026-11-04T13:05:00Z",
            denied_services: ["elasticache"],
          }),
          healthy("Production"),
        ],
      },
      NOW,
    );
    expect(answer.kind).toBe("disconnected");
    expect(answer.segments[0].text).toBe(`Staging disconnected since ${local("2026-11-04T13:05:00Z")}`);
    expect(answer.segments[1].text).toBe("; 1 account still connected");
    // The denied service is still in the payload, but the worst problem wins.
    expect(answer.segments.map((s) => s.text).join("")).not.toContain("ElastiCache");
    expect(kinds(answer.segments)).toEqual(["critical"]);
  });

  it("counts only the accounts that are still connected, not all rows", () => {
    const answer = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [
          account({ status: "disconnected" }),
          account({ status: "disconnected", account_id: "777788889999", display_name: "Shared" }),
          healthy("Production"),
        ],
      },
      NOW,
    );
    expect(answer.segments[0].text).toMatch(/^Staging disconnected/);
    expect(answer.segments[0].text).toContain("and 1 more");
    expect(answer.segments[1].text).toBe("; 1 account still connected");
  });

  it("names the disconnected account alone when nobody else is connected", () => {
    const answer = awsSettingsAnswer(
      { enabled: true, accounts: [account({ status: "disconnected" })] },
      NOW,
    );
    expect(answer.segments[1].text).toBe("; no other accounts connected");
  });

  it("puts denied ahead of unenabled regions and names one service", () => {
    const answer = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [
          account({ denied_services: ["elasticache"] }),
          healthy("Production", "111122223333"),
          healthy("Shared", "777788889999"),
        ],
      },
      NOW,
    );
    expect(answer.kind).toBe("denied");
    expect(answer.segments.map((s) => s.text).join("")).toBe(
      "3 accounts connected; Staging is missing ElastiCache access",
    );
    expect(answer.segments[1].tone).toBe("critical");
    expect(kinds(answer.segments)).toEqual(["critical"]);
  });

  it("falls back to a generic name when the denied service is not named", () => {
    const answer = awsSettingsAnswer(
      { enabled: true, accounts: [account({ denied_services: [""] })] },
      NOW,
    );
    expect(answer.kind).toBe("denied");
    expect(answer.segments[1].text).toBe("; Staging is missing access to a service");
  });

  it("counts further accounts that need access fixed", () => {
    const answer = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [
          account({ denied_services: ["elasticache"] }),
          account({ account_id: "777788889999", display_name: "Shared", denied_services: ["rds"] }),
        ],
      },
      NOW,
    );
    expect(answer.segments[2].text).toBe("; 1 more account needs access fixed");
  });

  it("mentions cost data only when a paid read is on", () => {
    const off = awsSettingsAnswer(
      { enabled: true, accounts: [account({ denied_services: ["elasticache"] })] },
      NOW,
    );
    expect(off.segments.map((s) => s.text).join("")).not.toContain("cost data on");

    const on = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [account({ denied_services: ["elasticache"] })],
        optional_data: { cost_explorer: { on: 1 } },
      },
      NOW,
    );
    expect(on.segments[on.segments.length - 1].text).toBe("; cost data on");
  });

  it("reports regions not enabled after denied and before all-good", () => {
    const answer = awsSettingsAnswer(
      {
        enabled: true,
        accounts: [
          account({
            services: {
              total: 24,
              readable: 24,
              not_used: 0,
              not_checked: 0,
            },
            denied_services: [],
            not_on_plan_services: [],
          }),
        ],
      },
      NOW,
    );
    expect(answer.kind).toBe("regions");
    expect(answer.segments.map((s) => s.text).join("")).toBe(
      "1 account connected; Staging has 1 region not enabled",
    );
    expect(kinds(answer.segments)).toEqual(["warn"]);
  });

  it("says all good only when nothing above applies", () => {
    const answer = awsSettingsAnswer(
      { enabled: true, accounts: [healthy("Production"), healthy("Staging", "444455556666")] },
      NOW,
    );
    expect(answer.kind).toBe("ok");
    expect(answer.segments).toEqual([
      { text: "All good across 2 accounts", tone: "ok" },
    ]);
  });

  it("colours exactly one segment in every state", () => {
    const fixtures = [
      awsSettingsAnswer({ enabled: false, accounts: [] }, NOW),
      awsSettingsAnswer({ enabled: true, accounts: [] }, NOW),
      awsSettingsAnswer({ enabled: true, accounts: [account({ status: "disconnected" })] }, NOW),
      awsSettingsAnswer({ enabled: true, accounts: [account({ denied_services: ["rds"] })] }, NOW),
      awsSettingsAnswer({ enabled: true, accounts: [healthy("Production")] }, NOW),
    ];
    for (const answer of fixtures) {
      expect(kinds(answer.segments)).toHaveLength(1);
      expect(answerWorstTone(answer)).toBe(kinds(answer.segments)[0]);
    }
  });
});

describe("account rows", () => {
  it("writes connected freshness from the check time", () => {
    const row = accountRow(account(), NOW);
    expect(row.statusLabel).toBe("Connected");
    expect(row.statusDetail).toBe("checked 12 s ago");
    expect(row.servicesLabel).toBe("19 of 24 readable");
    expect(row.deniedLabel).toBe("ElastiCache: Denied");
    expect(row.regionsLabel).toBe("2 of 3");
    expect(row.regionsDetail).toBe("1 not enabled");
    expect(row.apiLabel).toBe("3 of 4 req/s");
    expect(row.apiFraction).toBeCloseTo(0.75);
    expect(row.fromConfig).toBe(false);
  });

  it("names the denied service only when one is denied", () => {
    const denied = accountRow(account({ denied_services: ["elasticache"] }), NOW);
    expect(denied.deniedLabel).toBe("ElastiCache: Denied");

    const clean = accountRow(
      account({
        services: {
          total: 24,
          readable: 20,
          not_used: 4,
          not_checked: 0,
        },
        denied_services: [],
        not_on_plan_services: [],
      }),
      NOW,
    );
    expect(clean.deniedLabel).toBeUndefined();
  });

  it("dates a disconnected row and never prints an age as if it were live", () => {
    const words = accountStatusWords(
      account({ status: "disconnected", disconnected_since: "2026-11-04T13:05:00Z" }),
      NOW,
    );
    expect(words.label).toBe("Disconnected");
    expect(words.detail).toBe(`since ${local("2026-11-04T13:05:00Z")}`);
    expect(words.connected).toBe(false);
  });

  it("names why a disconnected row lost access, in words", () => {
    const mismatch = accountStatusWords(
      account({ status: "disconnected", disconnected_since: "2026-11-04T13:05:00Z", error_code: "account_mismatch" }),
      NOW,
    );
    expect(mismatch.detail).toBe(`The AWS credentials belong to another account, since ${local("2026-11-04T13:05:00Z")}`);
    const noKey = accountStatusWords(
      account({ status: "disconnected", disconnected_since: null, error_code: "no_server_identity" }),
      NOW,
    );
    expect(noKey.detail).toBe("The Versus server has no AWS identity, reconnect to check again");
    expect(noKey.detail).not.toContain("no_server_identity");
  });

  it("does not invent a time when the server sent none", () => {
    const words = accountStatusWords(
      account({ status: "disconnected", disconnected_since: null }),
      NOW,
    );
    expect(words.detail).toBe("reconnect to check again");
  });

  it("marks config accounts read-only to the row", () => {
    expect(accountRow(account({ source: "config" }), NOW).fromConfig).toBe(true);
  });

  it("shows all-enabled regions without a false gap", () => {
    const row = accountRow(
      account({
        regions: { selected: ["us-east-1"], enabled: 1, not_enabled: [] },
      }),
      NOW,
    );
    expect(row.regionsLabel).toBe("1 of 1");
    expect(row.regionsDetail).toBe("all enabled");
  });

  it("keeps a stale Region opt-in read through the settings normalizer", () => {
    // Shaped like the wire payload: only the fields the server sends.
    const raw = {
      enabled: true,
      accounts: [
        account({
          regions: {
            selected: ["af-south-1", "us-east-1"],
            enabled: 1,
            not_enabled: [],
            status_unknown: ["af-south-1"],
            status_read_at: "2026-11-04T14:08:06Z",
          },
        }),
      ],
    } as unknown as AwsSettings;
    const settings = normalizeAwsSettings(raw);
    const regions = settings.accounts[0].regions;
    expect(regions.status_unknown).toEqual(["af-south-1"]);
    expect(regions.status_read_at).toBe("2026-11-04T14:08:06Z");
    const row = accountRow(settings.accounts[0], NOW);
    expect(row.regionsLabel).toBe("1 of 2");
    expect(row.regionsDetail).toBe(
      `af-south-1: opt-in status not read since ${fmtClockOrDay("2026-11-04T14:08:06Z", NOW.toISOString())}`,
    );
    expect(row.regionsDetail).not.toMatch(/all enabled/);
  });

  it("keeps the API bar empty when the budget is unknown", () => {
    const row = accountRow(
      account({ api_use: { used_rps: 3, budget_rps: 0 } }),
      NOW,
    );
    expect(row.apiFraction).toBe(0);
    expect(row.apiLabel).toBe("3 of 0 req/s");
  });
});

describe("label maps", () => {
  it("names all 24 catalog services with unique keys", () => {
    expect(AWS_SERVICE_TOTAL).toBe(24);
    const keys = new Set(AWS_SERVICE_CATALOG.map((s) => s.key));
    expect(keys.size).toBe(24);
    expect(serviceLabel("elasticache")).toBe("ElastiCache");
    expect(serviceLabel("step-functions")).toBe("Step Functions");
    expect(serviceLabel("mystery")).toBe("mystery");
  });

  it("names the collector-only services properly", () => {
    expect(serviceLabel("appregistry")).toBe("AppRegistry");
    expect(serviceLabel("guardduty")).toBe("GuardDuty");
    expect(serviceLabel("inspector")).toBe("Inspector");
    expect(serviceLabel("access-analyzer")).toBe("IAM Access Analyzer");
    expect(serviceLabel("security-hub")).toBe("Security Hub");
    expect(serviceLabel("tagging")).toBe("Tagging");
    expect(serviceLabel("vpc")).toBe("VPC");
    expect(AWS_SERVICE_TOTAL).toBe(24);
  });

  it("keeps a probe failure in the not-checked vocabulary", () => {
    expect(notCheckedReason("throttled")).toBe("AWS throttled, retrying");
    expect(notCheckedReason("Throttling")).toBe("AWS throttled, retrying");
    expect(notCheckedReason("timeout")).toBe("AWS timed out, retrying");
    expect(notCheckedReason("network")).toBe("Network error, retrying");
    expect(notCheckedReason(undefined)).toBe("AWS did not answer, retrying");
    expect(notCheckedReason("throttled")).not.toContain("Denied");
  });

  it("writes a status as words plus the service name", () => {
    expect(serviceStatusText("elasticache", "denied")).toBe("ElastiCache: Denied");
    expect(serviceStatusText("ec2", "readable")).toBe("EC2: Readable");
    expect(serviceStatusText("ecs", "not_checked", "throttled")).toBe(
      "ECS: Not checked: AWS throttled, retrying",
    );
  });

  it("words a sync gap for a service missing in the region", () => {
    expect(gapWords("not_available_in_region")).toBe("Not offered in this Region");
  });

  it("words a capped read with its count, never the raw word or a zero", () => {
    expect(gapWords("capped")).toBe("Not all read");
    expect(gapWords({ reason: "capped" })).toBe("Not all read");
    expect(gapWords({ reason: "capped", seen: 28, total: 35 })).toBe("28 of 35 read");
    expect(gapWords({ reason: "capped", seen: 28, total: 0 })).toBe("28+ read");
    expect(gapWords({ reason: "capped", seen: 28, total: 20 })).toBe("28+ read");
    expect(gapWords({ reason: "capped", seen: 500 })).toBe("500+ read");
    expect(gapWords({ reason: "capped", seen: 0, total: 35 })).toBe("0+ read");
    expect(gapWords({ reason: "capped", seen: 3000 })).toBe("3,000+ read");
    expect(gapWords({ reason: "capped", seen: 1200, total: 3500 })).toBe("1,200 of 3,500 read");
    expect(gapWords({ reason: "throttled", seen: 3, total: 5 })).toBe("Not checked: AWS throttled, retrying");
  });

  it("lists a capped gap on a first-sync row in words", () => {
    const progress = syncProgress({
      state: "partial",
      synced_at: null,
      first_sync: true,
      units_done: 2,
      units_total: 2,
      services: [
        { service: "lambda", state: "ok", units_done: 1, units_total: 1, last_good_at: null, gaps: [{ reason: "capped", seen: 50, total: 80 }] },
        { service: "ec2", state: "failed", units_done: 1, units_total: 1, last_good_at: null, gaps: ["capped"] },
      ],
    });
    const words = progress.rows.flatMap((r) => [r.word, ...r.gaps]);
    expect(words).not.toContain("capped");
    expect(progress.rows.find((r) => r.service === "lambda")?.gaps).toEqual(["50 of 80 read"]);
    expect(progress.rows.find((r) => r.service === "ec2")?.word).toBe("Not all read");
  });

  it("shows a synced service with unread data as a neutral Read, never a green Ready", () => {
    const service = (name: string, gaps: Array<string | { reason: string; seen?: number; total?: number }>) =>
      ({ service: name, state: "ok" as const, units_done: 1, units_total: 1, last_good_at: null, gaps });
    const progress = syncProgress({
      state: "ok",
      synced_at: null,
      first_sync: true,
      units_done: 8,
      units_total: 8,
      services: [
        service("lambda", [{ reason: "capped", seen: 50 }]),
        service("rds", ["not_checked"]),
        service("ec2", []),
        service("ecs", ["throttled"]),
        service("ebs", ["denied"]),
        service("health", ["not_on_plan"]),
        service("efs", ["not_available_in_region"]),
        service("iam", ["optional_data_off"]),
      ],
    });
    const row = (name: string) => progress.rows.find((r) => r.service === name);
    expect(row("lambda")).toMatchObject({ kind: "read", word: "Read", gaps: ["50+ read"] });
    expect(row("rds")).toMatchObject({ kind: "read", word: "Read", gaps: ["Not checked"] });
    expect(row("ec2")).toMatchObject({ kind: "ready", word: "Ready", gaps: [] });
    expect(row("ecs")).toMatchObject({ kind: "read", word: "Read", gaps: ["Not checked: AWS throttled, retrying"] });
    expect(row("ebs")).toMatchObject({ kind: "read", word: "Read", gaps: ["Denied"] });
    expect(row("health")).toMatchObject({ kind: "read", word: "Read", gaps: ["Not on this support plan"] });
    expect(row("efs")).toMatchObject({ kind: "ready", word: "Ready", gaps: ["Not offered in this Region"] });
    // Optional data left off is unread, not refused: never a green Ready.
    expect(row("iam")).toMatchObject({ kind: "read", word: "Read", gaps: ["Optional data off"] });
    expect(progress.label).toBe("8 of 8 ready");
  });

  it("words a capped gap on the Changes and compare views", () => {
    expect(gapReasonText("capped")).toBe("not all read");
  });

  it("names a support-plan gap and service as not on this support plan, never Not enabled", () => {
    expect(gapWords("not_on_plan")).toBe("Not on this support plan");
    expect(serviceStatusLabel("not_on_plan")).toBe("Not on this support plan");
    expect(gapWords("brand_new_reason")).toBe("brand new reason");
  });

  it("names a not-used probe with a known regional cause instead of Not used", () => {
    expect(serviceStatusLabel("not_used", "not_available_in_region")).toBe("Not offered in this Region");
    expect(serviceStatusText("eks", "not_used", "not_available_in_region")).toBe(
      "EKS: Not offered in this Region",
    );
    expect(serviceStatusLabel("not_used")).toBe("Not used");
  });

  it("names known regions and falls back to the code", () => {
    expect(regionLabel("us-east-1")).toBe("US East (N. Virginia)");
    expect(regionLabel("ca-central-1")).toBe("Canada (Central)");
    expect(regionLabel("ap-northeast-2")).toBe("Asia Pacific (Seoul)");
    expect(regionLabel("eu-south-2")).toBe("Europe (Spain)");
    expect(regionLabel("ap-southeast-5")).toBe("Asia Pacific (Malaysia)");
    expect(regionLabel("me-south-1")).toBe("Middle East (Bahrain)");
    expect(regionLabel("xx-nowhere-9")).toBe("xx-nowhere-9");
  });

  it("translates privacy payload codes", () => {
    expect(privacyLabel("allowlisted_tag_values")).toBe("Shared tag values");
    expect(privacyLabel("something_new")).toBe("something_new");
  });
});

describe("privacy and optional data lines", () => {
  it("summarises paid reads per account count", () => {
    const data: AwsOptionalData = {
      cost_explorer: { on: 3 },
      config: { on: 2 },
      security_hub: { on: 1 },
    };
    expect(optionalDataSummary(data, 3)).toBe(
      "Cost on in all accounts, Config in 2, Security Hub in 1",
    );
    expect(optionalDataSummary({}, 3)).toBe("none on");
    expect(optionalDataSummary({ cost_explorer: { on: 1 } }, 1)).toBe(
      "Cost on in all accounts",
    );
  });

  it("prints the configured provider and model", () => {
    const privacy = {
      sent: [],
      never_sent: [],
      tag_value_allowlist: [],
      tag_value_allowlist_source: "wizard",
      ai: { enabled: true, provider: "claude", model: "sonnet-4" },
      self_test: { passing: true, last_run_at: null, leaks_24h: 0 },
    };
    expect(aiModelLine(privacy)).toBe("AI model: claude, sonnet-4");
    expect(
      aiModelLine({ ...privacy, ai: { enabled: false, provider: "claude", model: "sonnet-4" } }),
    ).toBe("AI is off — nothing is sent");
  });

  it("says the leak check passed with its count", () => {
    expect(
      selfTestLine({ passing: true, last_run_at: null, leaks_24h: 0 }, NOW),
    ).toBe("Leak check: passing, 0 leaks in 24 h");
    expect(
      selfTestLine({ passing: false, last_run_at: "2026-11-04T14:15:00Z", leaks_24h: 1 }, NOW),
    ).toBe(`Leak check: failing, last run ${local("2026-11-04T14:15:00Z")}, 1 leak in 24 h`);
  });
});

describe("connect wizard derivations", () => {
  const services: AwsDraftService[] = [
    { service: "ec2", status: "readable" },
    { service: "lambda", status: "readable" },
    { service: "kinesis", status: "not_used" },
    { service: "elasticache", status: "denied", fix_actions: ["elasticache:Describe*"] },
    { service: "aws-health", status: "not_on_plan" },
    { service: "ecs", status: "not_checked", error_code: "throttled" },
  ];

  it("counts what landed and leaves the rest pending", () => {
    const counts = deriveDraftCounts(services);
    expect(counts).toMatchObject({
      total: 24,
      readable: 2,
      not_used: 1,
      denied: 1,
      not_on_plan: 1,
      not_checked: 1,
      pending: 18,
    });
    expect(draftIsRunning(services)).toBe(true);
    expect(draftIsRunning(AWS_SERVICE_CATALOG.map((s) => ({ service: s.key, status: "readable" as const })))).toBe(false);
  });

  it("does not double count a service reported twice", () => {
    const counts = deriveDraftCounts([
      { service: "ec2", status: "not_checked", error_code: "throttled" },
      { service: "ec2", status: "readable" },
    ]);
    expect(counts.readable + counts.not_checked).toBe(1);
  });

  it("writes the legend without hiding a retry", () => {
    expect(legendWords(deriveDraftCounts(services))).toBe(
      "2 readable, 1 not used, 1 denied, 1 not on this support plan, 1 not checked, 18 checking",
    );
  });

  it("builds one copyable fix per denied service", () => {
    const fixes = deniedFixes(services, "arn:aws:iam::444455556666:role/versus-reader");
    expect(fixes).toHaveLength(1);
    expect(fixes[0].fix).toBe("Add elasticache:Describe* to versus-reader");
    expect(serviceFixText("dynamodb", "arn:aws:iam::1:role/read-only")).toBe(
      "Add dynamodb:ListTables, dynamodb:DescribeTable to read-only",
    );
    expect(serviceFixText("unknown", "arn:aws:iam::1:role/x")).toBe(
      "Add the missing permission to x",
    );
  });

  it("reads the role name and account id out of the ARN", () => {
    expect(roleNameFromArn("arn:aws:iam::444455556666:role/team/versus-reader")).toBe(
      "versus-reader",
    );
    expect(roleNameFromArn("")).toBe("versus-reader");
    expect(accountIdFromRoleArn("arn:aws:iam::444455556666:role/versus-reader")).toBe(
      "444455556666",
    );
    expect(accountIdFromRoleArn("not-an-arn")).toBeUndefined();
    expect(defaultAccountName("arn:aws:iam::444455556666:role/versus-reader")).toBe(
      "AWS account 444455556666",
    );
  });

  it("writes the assume result in milliseconds or as a failure", () => {
    expect(assumeWords({ ok: true, latency_ms: 212 })).toBe("Role assumed in 212 ms");
    expect(assumeWords({ ok: true })).toBe("Role assumed");
    expect(assumeWords({ ok: false, error_code: "external_id_mismatch" })).toBe(
      "Role could not be assumed",
    );
  });
});

describe("refresh in progress wording", () => {
  it("puts refresh_in_progress into short plain words", () => {
    const info = awsErrorText("refresh_in_progress");
    expect(`${info.title}. ${info.detail}`).toBe("A cost refresh is running. Try again in a few seconds.");
    expect(awsErrorFrom(new ApiError(409, "refresh_in_progress", { error: "refresh_in_progress" }))).toBe(info);
    expect(awsErrorText("busy").code).toBe("unknown");
  });
});

describe("times of day", () => {
  it("prints AWS settings times in the viewer's clock with no zone suffix, through the formatter the Changes page uses", () => {
    const late = new Date("2026-11-04T23:40:00Z");
    const line = selfTestLine({ passing: true, last_run_at: "2026-11-04T23:30:00Z", leaks_24h: 0 }, late);
    expect(line).toBe(`Leak check: passing, last run ${fmtClockOrDay("2026-11-04T23:30:00Z", late.toISOString())}, 0 leaks in 24 h`);
    expect(line).not.toContain("UTC");
  });

  it("Settings and Changes print the same disconnect instant identically", () => {
    const at = "2026-11-04T13:05:00Z";
    const changes = disconnectedText({ as_of: "2026-11-04T12:50:00Z", disconnected_at: at }, at, NOW.toISOString());
    const settings = accountStatusWords(account({ status: "disconnected", disconnected_since: at }), NOW).detail;
    const banner = awsSettingsAnswer({ enabled: true, accounts: [account({ status: "disconnected", disconnected_since: at })] }, NOW).segments[0].text;
    const clock = changes.match(/^Disconnected (\d{2}:\d{2});/)?.[1];
    expect(clock).toBeTruthy();
    expect(settings).toBe(`since ${clock}`);
    expect(banner).toBe(`Staging disconnected since ${clock}`);
  });
});

describe("an instant from an earlier local day", () => {
  // Los Angeles just past midnight on Nov 19; the disconnect fell at 23:50 on Nov 18.
  const tz = process.env.TZ;
  beforeEach(() => {
    process.env.TZ = "America/Los_Angeles";
  });
  afterEach(() => {
    process.env.TZ = tz;
  });

  it("Settings and Changes print a disconnect from the previous local day with the same date and time", () => {
    const now = new Date("2026-11-19T08:00:42Z");
    const since = "2026-11-19T07:50:37Z";
    const disconnected = account({ status: "disconnected", disconnected_since: since });
    const settings = accountStatusWords(disconnected, now).detail;
    const banner = awsSettingsAnswer({ enabled: true, accounts: [disconnected] }, now).segments[0].text;
    const changes = disconnectedText({ as_of: "2026-11-19T07:35:00Z", disconnected_at: since }, since, now.toISOString());
    expect(settings).toBe("since Nov 18 23:50");
    expect(banner).toBe("Staging disconnected since Nov 18 23:50");
    expect(changes).toBe("Disconnected Nov 18 23:50; as of Nov 18 23:35");
  });
});

describe("before the first health check", () => {
  // A config account with regions "auto" right after boot: no check has run,
  // so the server still reports zero counts and no regions.
  function unchecked(): AwsAccount {
    return healthy("Harness", "123456789012");
  }
  const fresh = (): AwsAccount => ({
    ...unchecked(),
    source: "config",
    checked_at: null,
    services: { total: 24, readable: 0, not_used: 0, not_checked: 0 },
    regions: { selected: [], enabled: 0, not_enabled: [] },
  });

  it("waits instead of saying all good over zero counts", () => {
    const answer = awsSettingsAnswer({ enabled: true, accounts: [fresh()] }, NOW);
    expect(answer.kind).toBe("checking");
    expect(answer.segments.map((s) => s.text).join("")).toBe("Checking 1 account");
    expect(kinds(answer.segments)).toEqual([]);
  });

  it("shows waiting words in the row, never 0 of 24 or 0 of 0", () => {
    const row = accountRow(fresh(), NOW);
    expect(row.statusDetail).toBe("Waiting for first check");
    expect(row.servicesLabel).toBe("Waiting");
    expect(row.regionsLabel).toBe("Waiting");
    expect(row.regionsDetail).toBe("");
  });

  it("says the first sync is running, not all good, and waits for the readable count", () => {
    const sync = {
      state: "syncing" as const,
      synced_at: "2026-11-04T14:20:58Z",
      first_sync: true,
      units_done: 6,
      units_total: 26,
      services: [],
    };
    // Synced units land before the access check: no readable count yet.
    const early = { ...fresh(), services: { total: 24, readable: 0, not_used: 0, not_checked: 24 }, sync };
    const checking = awsSettingsAnswer({ enabled: true, accounts: [early] }, NOW);
    expect(checking.segments.map((s) => s.text).join("")).toBe("Checking 1 account");
    expect(accountRow(early, NOW).servicesLabel).toBe("Waiting");

    // The check is done but the first sync still runs.
    const checked = { ...healthy("Harness", "123456789012"), sync };
    const syncing = awsSettingsAnswer({ enabled: true, accounts: [checked] }, NOW);
    expect(syncing.kind).toBe("syncing");
    expect(syncing.segments.map((s) => s.text).join("")).toBe("First sync running");
    expect(kinds(syncing.segments)).toEqual([]);
    expect(accountRow(checked, NOW).servicesLabel).toBe("23 of 24 readable");

    const done = { ...checked, sync: { ...sync, state: "ok" as const, first_sync: false, units_done: 26 } };
    expect(awsSettingsAnswer({ enabled: true, accounts: [done] }, NOW).kind).toBe("ok");
  });

  it("counts again once the check has run", () => {
    const row = accountRow({ ...fresh(), checked_at: "2026-11-04T14:20:48Z" }, NOW);
    expect(row.servicesLabel).toBe("0 of 24 readable");
    expect(awsSettingsAnswer({ enabled: true, accounts: [unchecked()] }, NOW).kind).toBe("ok");
  });
});
