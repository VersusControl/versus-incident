// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, screen, waitFor } from "@testing-library/react";
import { api, ApiError, type AwsIssueReport } from "@/lib/api";
import { IssuesReportPage } from "./IssuesReportPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView } from "../shared/estateFixtures";
import { issuesReport } from "./issuesFixtures";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsIssuesReport: vi.fn(), awsCoverage: vi.fn(), awsSettings: vi.fn(), getSSODeployment: vi.fn() } };
});

beforeEach(() => {
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.mocked(api.getSSODeployment).mockRejectedValue(new ApiError(404, "not found"));
  window.print = vi.fn();
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function render(report: AwsIssueReport, path = "/aws/issues/report?print=1") {
  vi.mocked(api.awsIssuesReport).mockResolvedValue(report);
  return renderAwsPage(<IssuesReportPage />, path, "/aws/issues/report");
}

const section = (name: string) => document.querySelector(`[data-report-section="${name}"]`) as HTMLElement | null;

describe("AWS issues report", () => {
  it("prints the filters, each number once, the warning line with every source not read, and three sections", async () => {
    render(issuesReport());
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(document.body.textContent).toContain("As of 2026-11-25 14:15 UTC");
    const filters = document.querySelector("[data-filters]")?.textContent ?? "";
    expect(filters).toContain("Kind All");
    expect(filters).toContain("Severity All");
    expect(filters).toContain("State All");
    const nums = Object.fromEntries([...document.querySelectorAll("[data-summary] [data-number]")].map((n) => [n.getAttribute("data-number"), n.querySelector("dd")?.textContent]));
    expect(nums).toEqual({ Open: "7", Critical: "1", High: "2", "Worth a look": "4", Rejected: "3", Accounts: "4/4" });
    const warning = document.querySelector("[data-warning-line]")?.textContent ?? "";
    expect(warning).toContain("Data not complete: 1 source not read");
    expect(warning).toContain("Function URL auth: 28 of 35 read, denied in 111122223333 and 444455556666");
    expect(document.querySelector("[data-capped]")).toBeNull();
    expect(section("Act now")?.querySelectorAll("[data-row]")).toHaveLength(2);
    expect(section("Worth a look")?.querySelectorAll("[data-row]")).toHaveLength(1);
    expect(section("Rejected")?.querySelectorAll("[data-row]")).toHaveLength(2);
    await waitFor(() => expect(window.print).toHaveBeenCalledTimes(1));
  });

  it("says severity and state in words, so it reads in grey", async () => {
    render(issuesReport());
    await screen.findByRole("heading", { name: "AWS issues" });
    const words = [...document.querySelectorAll("[data-severity-word]")].map((e) => e.textContent);
    expect(words).toEqual(["Critical", "High", "Medium", "High", "Medium"]);
    expect(section("Act now")?.textContent).toContain("Acknowledged");
    expect(section("Worth a look")?.textContent).toContain("What to do: Limit the public endpoint to your addresses: aws eks update-cluster-config");
  });

  it("prints rejected issues with who, when, the review date and the full reason as text", async () => {
    render(issuesReport());
    await screen.findByRole("heading", { name: "AWS issues" });
    const rows = section("Rejected")?.querySelectorAll("[data-row]") ?? [];
    const parts = [...rows[1].querySelectorAll("[data-row-where] > span")].map((e) => e.textContent);
    expect(parts.slice(-2)).toEqual(["rejected by admin@local on 2026-11-21", "review on 2027-01-15"]);
    expect(rows[1].querySelector("[data-reason]")?.textContent).toBe(
      "Reason: <b>Access</b> limited by the VPN allowlist at the company edge, which every engineer has to pass through first",
    );
    expect(rows[1].querySelector("b")).toBeNull();
  });

  it("says a report over 1,000 issues is capped", async () => {
    render(issuesReport({ rows: 1234, included: 1000, capped: true, capped_text: "more than 1,000, not all included" }));
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(document.querySelector("[data-capped]")?.textContent).toBe("Issues: more than 1,000, not all included. This report holds 1,000 of 1,234.");
  });

  it("prints no warning line when every source was read", async () => {
    render(issuesReport({ warning: null, not_read: [] }));
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(document.querySelector("[data-warning-line]")).toBeNull();
  });

  it("never prints an unread count as zero", async () => {
    render(
      issuesReport({
        summary: { open: 0, critical: 0, high: 0, worth_a_look: 0, accounts_read: 0, accounts_total: 4, rejected_count: 0 },
        sections: { act_now: [], worth_a_look: [], rejected: [] },
      }),
    );
    await screen.findByRole("heading", { name: "AWS issues" });
    for (const k of ["Open", "Critical", "High", "Worth a look"]) {
      expect(document.querySelector(`[data-summary] [data-number="${k}"] dd`)?.textContent).toBe("—");
    }
    // Rejections are stored decisions, known without a read, as on the queue's Rejected tab.
    expect(document.querySelector('[data-summary] [data-number="Rejected"] dd')?.textContent).toBe("0");
    expect(section("Act now")?.textContent).toContain("Not assessed: no account was read");
  });

  it("asks the report API for the queue's filters and prints only the Rejected section for the Rejected tab", async () => {
    render(issuesReport({ filters: { state: "rejected", kind: "security" } }), "/aws/issues/report?state=rejected&kind=security&print=1");
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(api.awsIssuesReport).toHaveBeenCalledWith(expect.objectContaining({ state: "rejected", kind: "security" }));
    expect(document.querySelector("[data-filters]")?.textContent).toContain("State Rejected");
    expect(document.querySelector("[data-filters]")?.textContent).toContain("Kind Security");
    expect(section("Act now")).toBeNull();
    expect(section("Rejected")).not.toBeNull();
    expect(screen.getByRole("link", { name: "‹ Issues" }).getAttribute("href")).toBe("/aws/issues?kind=security&tab=rejected");
  });

  it("names the org only when it is not the open-source default", async () => {
    vi.mocked(api.getSSODeployment).mockResolvedValue({ org: "northwind" } as Awaited<ReturnType<typeof api.getSSODeployment>>);
    render(issuesReport());
    await screen.findByRole("heading", { name: "AWS issues — northwind" });
  });

  it("asks for the tier and the search, prints them with the Region, and lists both sections the server sent", async () => {
    render(
      issuesReport({ filters: { tier: "act_now", q: "checkout", region: "eu-west-1" } }),
      "/aws/issues/report?tier=act_now&q=checkout&region=eu-west-1&print=1",
    );
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(api.awsIssuesReport).toHaveBeenCalledWith(expect.objectContaining({ tier: "act_now", q: "checkout", region: "eu-west-1" }));
    const filters = document.querySelector("[data-filters]")?.textContent ?? "";
    expect(filters).toContain("Tier Act now");
    expect(filters).toContain("Search “checkout”");
    expect(document.querySelector("[data-scope]")?.textContent).toContain("Regions: eu-west-1");
    expect(section("Act now")).not.toBeNull();
    expect(section("Worth a look")).not.toBeNull();
  });

  it("prints the server's place words and account name", async () => {
    const base = issuesReport();
    render({ ...base, sections: { ...base.sections, act_now: [{ ...base.sections.act_now[0], where: "cluster ci-eks", account_name: "platform" }] } });
    await screen.findByRole("heading", { name: "AWS issues" });
    const where = section("Act now")?.querySelector("[data-row-where]") as HTMLElement;
    expect([...where.querySelectorAll(":scope > span")].map((e) => e.textContent)).toEqual(["platform", "eu-west-1", "cluster ci-eks", "existed when first read"]);
    // Laid out with a gap; the text still reads with spaces when copied.
    expect(where.textContent).toBe("platform eu-west-1 cluster ci-eks existed when first read");
  });

  it("separates a row's parts with spacing, never a dot", async () => {
    render(issuesReport());
    await screen.findByRole("heading", { name: "AWS issues" });
    for (const row of document.querySelectorAll("[data-row]")) expect(row.textContent).not.toMatch(/[·•∙]/);
  });

  it("prints each command whole on its own line, and an administrator for the open-source caller", async () => {
    const base = issuesReport();
    const rejected = base.sections.rejected.map((r) => ({ ...r, rejection: r.rejection && { ...r.rejection, by: "gateway" } }));
    render({ ...base, sections: { ...base.sections, rejected } });
    await screen.findByRole("heading", { name: "AWS issues" });
    const code = section("Worth a look")?.querySelector("[data-report-command]") as HTMLElement;
    expect(code.tagName).toBe("CODE");
    expect(code.className).toContain("issues-command");
    expect(code.textContent).toBe("aws eks update-cluster-config --name 'prod-eks' \\\n  --resources-vpc-config publicAccessCidrs=203.0.113.0/24");
    expect(section("Rejected")?.textContent).toContain("rejected by an administrator on 2026-11-18");
    expect(section("Rejected")?.textContent).not.toContain("gateway");
  });

  it("does not print when the connector is off", async () => {
    vi.mocked(api.awsIssuesReport).mockResolvedValue({ enabled: false } as AwsIssueReport);
    renderAwsPage(<IssuesReportPage />, "/aws/issues/report?print=1", "/aws/issues/report");
    await waitFor(() => expect(document.querySelector("[data-aws-off]")).toBeTruthy());
    expect(window.print).not.toHaveBeenCalled();
  });

  it("shows the shared connector-off card with its Settings link and reads no report", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ enabled: false, summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    render(issuesReport());
    await waitFor(() => expect(document.querySelector("[data-aws-off]")).toBeTruthy());
    expect(screen.getByRole("link", { name: "Settings ›" }).getAttribute("href")).toBe("/aws/settings");
    expect(document.querySelector("[data-report-section]")).toBeNull();
    expect(api.awsIssuesReport).not.toHaveBeenCalled();
    expect(window.print).not.toHaveBeenCalled();
  });

  it("shows the no-accounts card, never a report of zeros, when no account is connected", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    render(issuesReport());
    await waitFor(() => expect(document.querySelector("[data-empty]")?.textContent).toContain("No AWS account is connected."));
    expect(document.querySelector("[data-report-section]")).toBeNull();
    expect(api.awsIssuesReport).not.toHaveBeenCalled();
  });
});
