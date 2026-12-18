import { describe, expect, it } from "vitest";
import {
  GLOBAL_REGION,
  accountCount,
  pickerRegions,
  regionOption,
  regionOptionText,
  regionsLabel,
  cappedLine,
  countText,
  countWords,
  coverageWarningText,
  correctionMoved,
  fmtEvery,
  linkLabel,
  linkSides,
  notGapsText,
  notReadLine,
  readState,
  sharePercent,
} from "./awsEstate";

describe("AWS estate wording", () => {
  it("adds + to an account count only when its own capped flag is set, not because the account is partial", () => {
    const partial = { read: "partial" as const, resources: 887, open_issues: 23 };
    const shown = (c: ReturnType<typeof accountCount>) => countText(c.n, c.state);
    expect(shown(accountCount({ ...partial, resources_capped: false }, "resources"))).toBe("887");
    expect(shown(accountCount({ ...partial, resources_capped: true }, "resources"))).toBe("887+");
    expect(accountCount({ ...partial, open_issues_capped: false }, "open_issues")).toEqual({ n: 23, state: "read" });
    expect(accountCount({ ...partial, open_issues_capped: true }, "open_issues")).toEqual({ n: 23, state: "capped" });
  });

  it("never prints a capped or unread count as exact", () => {
    expect(countWords(3000, "read")).toEqual({ value: "3,000", state: "read" });
    expect(countText(3000, "capped")).toBe("3,000+");
    expect(countWords(5, "not_read").value).toBe("—");
    expect(countWords(null, "read").state).toBe("not_read");
    expect(countWords(Number.NaN, "read").value).toBe("—");
  });

  it("draws a lower bound as N+ and keeps its meaning for screen readers", () => {
    expect(countWords(14, "read")).toEqual({ value: "14", state: "read" });
    expect(countWords(14, "capped")).toEqual({ value: "14+", label: "at least 14", state: "capped" });
    expect(countWords(0, "capped")).toEqual({ value: "0+", label: "at least 0", state: "capped" });
    // Unknown stays not read, never a zero, capped or not.
    expect(countWords(null, "capped")).toEqual({ value: "—", state: "not_read" });
    expect(countWords(undefined, "read")).toEqual({ value: "—", state: "not_read" });
    expect(countText(null, "capped")).toBe("not read");
  });

  it("reads a capped coverage row as N+ read, and Not all read only when no count was sent", () => {
    const row = (seen: number | undefined, detail?: string) => ({ seen, detail }) as unknown as Parameters<typeof cappedLine>[0];
    expect(cappedLine(row(3000))).toBe("3,000+ read");
    expect(cappedLine(row(3000, "known exploited ones first"))).toBe("3,000+ read, known exploited ones first");
    expect(cappedLine(row(0))).toBe("0+ read");
    expect(cappedLine(row(undefined))).toBe("Not all read");
    expect(cappedLine(row(Number.NaN))).toBe("Not all read");
  });

  it("writes the warning line only when a source was not read", () => {
    expect(coverageWarningText({ not_read: 3 })).toBe("Data not complete: 3 sources not read");
    expect(coverageWarningText({ not_read: 1 })).toBe("Data not complete: 1 source not read");
    expect(coverageWarningText({ not_read: 0 })).toBeNull();
    expect(coverageWarningText(null)).toBeNull();
  });

  it("reads a null count as not read and a capped flag as a lower bound", () => {
    expect(readState(null, false)).toBe("not_read");
    expect(readState(undefined, true)).toBe("not_read");
    expect(readState(0, false)).toBe("read");
    expect(readState(10, true)).toBe("capped");
    expect(sharePercent(null)).toBe("—");
    expect(sharePercent(62)).toBe("62%");
  });

  it("draws a link from one side unless every link behind it was read from both", () => {
    expect(linkSides({ seen_from: "both" })).toBe("both");
    expect(linkSides({ seen_from: "mixed" })).toBe("one");
    expect(linkSides({ seen_from: "one" })).toBe("one");
    // Inside one account a link has no sides: it is read whole.
    expect(linkSides({ seen_from: "" })).toBe("both");
    expect(linkLabel({ type: "alias_of", count: 58, count_capped: true })).toBe("DNS 58+");
    expect(linkLabel({ type: "alias_of", count: 58 })).toBe("DNS 58");
    expect(linkLabel({ type: "attached_to_transit", count: 1 })).toBe("Transit gateway");
  });

  it("sees a correction changed by someone else", () => {
    const c = { account_id: "1", kind: "rename" as const, group_id: "g", name: "A", created_at: "t1" };
    expect(correctionMoved(undefined, undefined)).toBe(false);
    expect(correctionMoved(c, { ...c })).toBe(false);
    expect(correctionMoved(undefined, c)).toBe(true);
    expect(correctionMoved(c, undefined)).toBe(true);
    expect(correctionMoved(c, { ...c, created_at: "t2" })).toBe(true);
  });

  it("words coverage rows", () => {
    const row = { source: "lambda", operation: "ListFunctionUrlConfigs", outcome: "not_read" as const, reason: "denied", accounts: ["a", "b"], seen: 28, total: 35 };
    expect(notReadLine(row, ["network", "prod"], 2)).toBe("28 of 35 read, denied in all 2 accounts");
    expect(notReadLine(row, ["network", "prod"], 4)).toBe("28 of 35 read, denied in network and prod");
    // The credential report off because optional data is off reads as a setting to turn on, not a refusal.
    const off = { source: "iam", operation: "GenerateCredentialReport", outcome: "not_read" as const, reason: "optional_data_off", accounts: ["a", "b"] };
    expect(notReadLine(off, ["network", "prod"], 2)).toBe("needs optional data on in Settings in all 2 accounts");
    expect(notGapsText({ services_not_offered: 7, regions_not_enabled: 0 })).toEqual({ text: "7 services not offered", parts: 1 });
    // Not set has three states: unknown is said, a known zero is left out, a count is shown.
    expect(notGapsText({ not_set: null, services_not_offered: 0, regions_not_enabled: 0 })).toEqual({ text: "Not set: unknown", parts: 1 });
    expect(notGapsText({ not_set: 0, services_not_offered: 0, regions_not_enabled: 0 })).toEqual({ text: "", parts: 0 });
    expect(notGapsText({ not_set: 121, services_not_offered: 0, regions_not_enabled: 1 })).toEqual({ text: "121 settings not set, 1 Region not turned on", parts: 2 });
  });

  it("names links with the mock-up words, by the call that read them, then their type", () => {
    expect(linkLabel({ type: "may_access", count: 1, source: "s3:GetBucketPolicy" })).toBe("Bucket policy");
    expect(linkLabel({ type: "may_access", count: 2, source: "kms:GetKeyPolicy" })).toBe("KMS key 2");
    expect(linkLabel({ type: "may_access", count: 1, source: "kms:GetKeyPolicy" }, "detail")).toBe("Key policy");
    expect(linkLabel({ type: "alias_of", count: 1, source: "route53:ListResourceRecordSets" }, "detail")).toBe("Alias record");
    expect(linkLabel({ type: "attached_to_transit", count: 1, source: "ec2:DescribeTransitGatewayAttachments" }, "detail")).toBe("Transit gateway attachment");
    expect(linkLabel({ type: "trusts", count: 2, source: "iam:ListRoles" })).toBe("Role trust 2");
    expect(linkLabel({ type: "origin", count: 1, kind: "inferred" }, "detail")).toBe("Origin hostname matches");
    expect(linkLabel({ type: "routes_to", count: 1 }, "detail")).toBe("Listener rule");
    expect(linkLabel({ type: "routes_to", count: 1 }, "detail", "elasticloadbalancing:targetgroup")).toBe("Registered target");
    expect(linkLabel({ type: "member_of", count: 1 })).toBe("Runs on cluster");
    expect(linkLabel({ type: "something_new", count: 1 })).toBe("something new");
  });

  it("names each call a summed link was read by, with its count", () => {
    const link = { type: "may_access", kind: "may_access" as const, count: 3, sources: { "kms:GetKeyPolicy": 2, "ecr:GetRepositoryPolicy": 1 } };
    expect(linkLabel(link)).toBe("KMS key 2, ECR repository 1");
    expect(linkLabel({ ...link, count_capped: true })).toBe("KMS key 2+, ECR repository 1+");
    expect(linkLabel({ type: "may_access", count: 2, sources: { "kms:GetKeyPolicy": 2 } })).toBe("KMS key 2");
    expect(linkLabel({ type: "may_access", count: 2 })).toBe("May access 2");
  });
});

describe("slower read intervals", () => {
  it("reads seconds in human units", () => {
    expect(fmtEvery(1200)).toBe("20 min");
    expect(fmtEvery(86400)).toBe("24 h");
    expect(fmtEvery(5400)).toBe("1 h 30 min");
    expect(fmtEvery(45)).toBe("45 s");
  });
});

describe("Regions picker", () => {
  it("counts Regions without global, the same from every page's sources", () => {
    // Overview, Issues and Topology pass the configured Regions; Resources adds its facet values, global among them.
    const configured = ["us-east-1", "eu-west-1", "eu-south-2"];
    const resources = pickerRegions(configured, ["eu-west-1", GLOBAL_REGION, "us-east-1"]);
    expect(regionsLabel(configured)).toBe("3 regions");
    expect(regionsLabel(resources)).toBe("3 regions");
    expect(regionsLabel(["eu-west-1"])).toBe("1 region");
    expect(regionsLabel([GLOBAL_REGION])).toBe("0 regions");
    expect(regionsLabel(["us-east-1", "unknown", GLOBAL_REGION, "eu-west-1"])).toBe("2 regions");
  });

  it("lists each Region once, sorted, with global last", () => {
    expect(pickerRegions(["us-east-1", GLOBAL_REGION], ["eu-west-1", "us-east-1", "", null])).toEqual(["eu-west-1", "us-east-1", GLOBAL_REGION]);
    expect(pickerRegions(["unknown", GLOBAL_REGION, "us-east-1"])).toEqual(["us-east-1", GLOBAL_REGION, "unknown"]);
  });

  it("labels an option with the Region code and its place, no separator and no read state", () => {
    expect(regionOption("ap-southeast-1")).toEqual({ value: "ap-southeast-1", label: "ap-southeast-1", detail: "Singapore" });
    expect(regionOption("ap-southeast-5")).toEqual({ value: "ap-southeast-5", label: "ap-southeast-5", detail: "Malaysia" });
    expect(regionOptionText("ap-southeast-1")).toBe("ap-southeast-1 Singapore");
    // A code with no known place shows the code alone.
    expect(regionOption("xx-nowhere-9")).toEqual({ value: "xx-nowhere-9", label: "xx-nowhere-9" });
    expect(regionOption(GLOBAL_REGION)).toEqual({ value: GLOBAL_REGION, label: "Global" });
    expect(regionOption("unknown")).toEqual({ value: "unknown", label: "Unknown region" });
    for (const code of ["us-east-1", "eu-west-1", "ap-southeast-1", "sa-east-1", "me-central-1", "ca-central-1", GLOBAL_REGION]) {
      expect(regionOptionText(code)).not.toMatch(/[·•∙()]| - | — |complete|unknown/);
    }
  });
});
