import { describe, expect, it } from "vitest";
import { costReadLabel, coverageTitle, humanise, notReadBadge, resourceTypeWords, sourceInSentence, sourceWords, type CoverageRow } from "./awsEstate";

// Every code Core sends for an account or source that was not read: the
// coverage read's account details, the settings outage codes and the gap
// reasons. None may reach the page as a raw key.
const CODES = [
  "not_read_yet",
  "account_disconnected",
  "credentials_invalid",
  "assume_role_failed",
  "account_mismatch",
  "no_server_identity",
  "role_not_found",
  "trust_denied",
  "external_id_mismatch",
  "session_duration_invalid",
  "region_disabled",
  "throttled",
  "timeout",
  "network",
  "refresh_in_progress",
  "denied",
  "not_on_plan",
  "not_checked",
  "capped",
  "not_enabled",
  "not_available_in_region",
];

describe("plain words for wire keys", () => {
  it.each(CODES)("names the not-read code %s in words, never the code", (code) => {
    const words = notReadBadge(code);
    expect(words).not.toBe(code);
    expect(words).toMatch(/^[A-Z]/);
    expect(words).not.toMatch(/_/);
    expect(words).not.toBe("Not read (see Settings)");
  });

  it("names the codes QA saw on the page", () => {
    expect(notReadBadge("assume_role_failed")).toBe("Read role could not be assumed");
    expect(notReadBadge("not_read_yet")).toBe("Not read yet");
  });

  it("never prints an unknown code, and keeps words the server already wrote", () => {
    expect(notReadBadge("some_future_code")).toBe("Not read (see Settings)");
    expect(notReadBadge("AccessDeniedException")).toBe("Not read (see Settings)");
    expect(notReadBadge("access denied")).toBe("Not read: access denied");
    expect(notReadBadge(undefined)).toBe("Not read");
  });

  it.each([
    ["nat-gateway", undefined, "NAT gateway"],
    ["network-interface", undefined, "Network interface"],
    ["route-table", undefined, "Route table"],
    ["security-group", undefined, "Security group"],
    ["transit-gateway-attachment", undefined, "Transit gateway attachment"],
    ["transit-gateway", undefined, "Transit gateway"],
    ["service", "ecs", "ECS service"],
    ["cluster", "eks", "EKS cluster"],
    ["target-group", undefined, "Target group"],
    ["something-brand-new", undefined, "Something brand new"],
  ])("names the resource type %s", (type, service, words) => {
    expect(resourceTypeWords(type, service)).toBe(words);
  });

  it.each([
    ["sqs", undefined, "SQS"],
    ["sns", undefined, "SNS"],
    ["eventbridge", undefined, "EventBridge"],
    ["kinesis", undefined, "Kinesis"],
    ["step-functions", undefined, "Step Functions"],
    ["tagging", undefined, "Tagging API"],
    ["appregistry", "ListAssociatedResources", "AppRegistry resources"],
    ["lambda", "ListFunctionUrlConfigs", "Function URL auth"],
    ["new-service", "DescribeNewThings", "Describe new things"],
  ])("names the coverage source %s %s", (source, operation, words) => {
    const row: CoverageRow = { source, operation, outcome: "not_read", reason: "denied", accounts: [] };
    expect(coverageTitle(row, (id) => id)).toBe(words);
  });

  it("humanises keys in sentence case", () => {
    expect(humanise("ListAssociatedResources")).toBe("List associated resources");
    expect(humanise("foo_bar-baz")).toBe("Foo bar baz");
  });
});

describe("labels for the reliability read sources", () => {
  const row = (source: string, operation?: string): CoverageRow => ({ source, operation, outcome: "not_read", reason: "denied", accounts: ["1"] });
  it.each([
    ["acm", undefined, "Certificates"],
    ["acm", "ListCertificates", "Certificate list"],
    ["acm", "DescribeCertificate", "Certificate details"],
    ["eks-insights", undefined, "EKS cluster insights"],
    ["eks-insights", "ListInsights", "EKS cluster insights"],
    ["eks-insights", "DescribeInsight", "EKS insight details"],
    ["service-quotas", undefined, "Service Quotas"],
    ["service-quotas", "GetServiceQuota", "Service quota limits"],
    ["support-dates", undefined, "End-of-support dates"],
    ["support-dates", "DescribeDBMajorEngineVersions", "Database version support dates"],
    ["support-dates", "DescribeClusterVersions", "Kubernetes version support dates"],
    ["rds-events", undefined, "Database events"],
    ["rds-events", "DescribeEvents", "Database event history"],
    ["s3", "GetBucketAcl", "Bucket ACL"],
    ["s3", "GetBucketWebsite", "Bucket website"],
    ["s3", "GetAccountPublicAccessBlock", "Account public access block"],
    ["network-acls", undefined, "Network ACLs"],
    ["network-acls", "DescribeNetworkAcls", "Network ACLs"],
    ["elb-listeners", undefined, "Load balancer listeners"],
    ["elb-listeners", "DescribeListeners", "Load balancer listeners"],
    ["lambda-urls", undefined, "Function URLs"],
    ["lambda-urls", "ListFunctionUrlConfigs", "Function URL auth"],
    ["api-gateway-auth", undefined, "API authorization"],
    ["api-gateway-auth", "GetApis", "HTTP APIs"],
    ["api-gateway-auth", "GetRoutes", "HTTP API route authorization"],
    ["api-gateway-auth", "GetResources", "REST API method authorization"],
    ["public-images", undefined, "Public snapshots and images"],
    ["rds-snapshots", undefined, "Database snapshot sharing"],
    ["rds-snapshots", "DescribeDBSnapshotAttributes", "Database snapshot sharing"],
    ["rds-snapshots", "DescribeDBClusterSnapshotAttributes", "Database cluster snapshot sharing"],
    ["credential-report", undefined, "IAM credential report"],
    ["credential-report", "GetCredentialReport", "IAM credential report"],
    ["credential-report", "GenerateCredentialReport", "IAM credential report (generate)"],
    ["role-use", undefined, "Role last use"],
    ["role-use", "GetRole", "Role last use"],
    ["role-use", "ListAttachedRolePolicies", "Role administrator policies"],
    ["ebs-volumes", undefined, "Detached volumes"],
    ["ebs-volumes", "DescribeVolumes", "Detached volumes"],
    ["guardduty", undefined, "GuardDuty"],
    ["guardduty", "ListDetectors", "GuardDuty detectors"],
    ["guardduty", "ListFindings", "GuardDuty findings"],
    ["guardduty", "GetFindings", "GuardDuty finding details"],
    ["inspector", undefined, "Inspector"],
    ["inspector", "BatchGetAccountStatus", "Inspector status"],
    ["inspector", "ListFindings", "Inspector findings"],
    ["access-analyzer", undefined, "IAM Access Analyzer"],
    ["access-analyzer", "ListAnalyzers", "Access Analyzer analyzers"],
    ["access-analyzer", "ListFindings", "Access Analyzer findings"],
    ["security-hub", undefined, "Security Hub"],
    ["security-hub", "ListFindingAggregators", "Security Hub finding aggregation"],
    ["security-hub", "GetFindings", "Security Hub findings"],
    ["config", undefined, "AWS Config"],
    ["config", "DescribeConfigurationRecorderStatus", "Config recorder status"],
    ["trails", "GetTrailStatus", "Trail logging status"],
    ["kms", "DescribeKey", "KMS key state"],
    ["guardduty", "GetDetector", "GuardDuty detector status"],
    ["role-use", "GetUserPolicy", "User inline policies"],
    ["iam", "GetUserPolicy", "User inline policies"],
  ])("%s %s reads %j", (source, operation, words) => {
    expect(coverageTitle(row(source, operation), (id) => id)).toBe(words);
  });

  it("names a source in words, and keeps an unknown one readable", () => {
    expect(sourceWords("support-dates")).toBe("End-of-support dates");
    expect(sourceWords("brand-new-source")).toBe("Brand new source");
    expect(coverageTitle(row("brand-new-source", "DoThing"), (id) => id)).toBe("Do thing");
  });
});

describe("cost card read labels", () => {
  it.each([
    ["network_acls", "Network ACLs"],
    ["listeners", "Load balancer listeners"],
    ["function_urls", "Function URLs"],
    ["api_auth", "API authorization"],
    ["public_images", "Public snapshots and images"],
    ["rds_snapshots", "Database snapshot sharing"],
    ["role_use", "Role last use"],
    ["detached_volumes", "Detached volumes"],
    ["rds_events", "Database events"],
    ["guardduty", "GuardDuty findings"],
    ["inspector", "Inspector findings"],
    ["access_analyzer", "Access Analyzer findings"],
    ["security_hub", "Security Hub findings"],
    ["brand_new_read", "Brand new read"],
  ])("%s reads %j", (key, words) => {
    expect(costReadLabel(key)).toBe(words);
  });
});

describe("source words inside a sentence", () => {
  it("lowercases a plain word and keeps names, acronyms and title-case names", () => {
    expect(sourceInSentence("Findings")).toBe("findings");
    expect(sourceInSentence("Load balancers")).toBe("load balancers");
    expect(sourceInSentence("Re-reads after changes")).toBe("re-reads after changes");
    expect(sourceInSentence("Function URLs")).toBe("function URLs");
    expect(sourceInSentence("API authorization")).toBe("API authorization");
    expect(sourceInSentence("Auto Scaling")).toBe("Auto Scaling");
    expect(sourceInSentence("CloudWatch")).toBe("CloudWatch");
    expect(sourceInSentence("Lambda")).toBe("Lambda");
    expect(sourceInSentence("IAM credential report")).toBe("IAM credential report");
  });
});
