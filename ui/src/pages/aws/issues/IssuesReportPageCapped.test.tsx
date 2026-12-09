// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, screen } from "@testing-library/react";
import { api, ApiError, type AwsIssueReport, type AwsIssueReportRow } from "@/lib/api";
import { IssuesReportPage } from "./IssuesReportPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView } from "../shared/estateFixtures";
import { DATA, PROD, issuesReport } from "./issuesFixtures";

// The printed report at its limits: a capped estate of 1,000 rows, every
// source not read named in words (the PDF is often printed in grey), the
// sections a cap cut short, and counts that are known even when no account
// was read.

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

const SEVERITIES = ["critical", "high", "medium", "low"] as const;

function rows(n: number, tier: "act_now" | "worth_a_look"): AwsIssueReportRow[] {
  return Array.from({ length: n }, (_, i) => ({
    id: `${tier}-${i}`,
    severity: SEVERITIES[i % 4],
    kind: "security",
    title: `${tier} issue ${i}`,
    account: PROD,
    region: "eu-west-1",
    owner: `arn:aws:s3:::bucket-${i}`,
    state: i % 3 === 0 ? "acknowledged" : i % 3 === 1 ? "regressed" : "open",
    confirm: "confirmed",
    since_text: "existed when first read",
  }));
}

/** A report the server capped: 1,000 open rows of 1,234 selected, none of the 40 rejected ones included. */
function cappedReport(overrides: Partial<AwsIssueReport> = {}): AwsIssueReport {
  return issuesReport({
    summary: { open: 1194, critical: 300, high: 300, worth_a_look: 400, accounts_read: 3, accounts_total: 4, rejected_count: 40 },
    warning: { not_read: 3 },
    not_read: [
      { source: "lambda", operation: "GetFunctionUrlConfig", outcome: "not_read", reason: "denied", accounts: [PROD, DATA], seen: 28, total: 35, title: "Function URL auth" },
      { source: "guardduty", outcome: "not_read", reason: "throttled", accounts: [PROD, DATA, "777788889999", "000011112222"], title: "GuardDuty findings" },
      { source: "health", outcome: "not_read", reason: "not_on_plan", accounts: [DATA], title: "AWS Health" },
    ],
    sections: { act_now: rows(600, "act_now"), worth_a_look: rows(400, "worth_a_look"), rejected: [] },
    rows: 1234,
    included: 1000,
    capped: true,
    ...overrides,
  });
}

describe("AWS issues report at its limits", () => {
  it("prints a capped report of 1,000 rows with severity and state as words on every row", async () => {
    render(cappedReport({ capped_text: undefined }));
    await screen.findByRole("heading", { name: "AWS issues" });
    // Without the server's words it still says the report is cut.
    expect(document.querySelector("[data-capped]")?.textContent).toBe("Issues: not all included. This report holds 1,000 of 1,234.");
    const printed = document.querySelectorAll("[data-row]");
    expect(printed).toHaveLength(1000);
    for (const row of printed) {
      const word = row.querySelector("[data-severity-word]")?.textContent ?? "";
      expect(["Critical", "High", "Medium", "Low"]).toContain(word);
      expect(row.lastElementChild?.textContent).toMatch(/^(Open|Acknowledged|Came back)$/);
    }
    expect(screen.getAllByText("Came back").length).toBeGreaterThan(0);
  });

  it("names every source not read in words, with the accounts and how much was read", async () => {
    render(cappedReport());
    await screen.findByRole("heading", { name: "AWS issues" });
    const warning = document.querySelector("[data-warning-line]") as HTMLElement;
    expect(warning.querySelector("p")?.textContent).toBe("Data not complete: 3 sources not read");
    const items = Array.from(warning.querySelectorAll("[data-not-read-list] li"), (li) => li.textContent);
    expect(items).toHaveLength(3);
    expect(items[0]).toBe("Function URL auth: 28 of 35 read, denied in 111122223333 and 444455556666");
    expect(items[1]).toMatch(/^GuardDuty findings: .+ in all 4 accounts$/);
    expect(items[2]).toMatch(/^AWS Health: .+ in 444455556666$/);
    // The warning comes before the capped line and the rows, so a reader sees it first.
    const order = [warning, document.querySelector("[data-capped]"), section("Act now")] as HTMLElement[];
    expect(order[0].compareDocumentPosition(order[1]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(order[1].compareDocumentPosition(order[2]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("counts the sources itself when the server sends the list without a warning", async () => {
    render(cappedReport({ warning: null, not_read: cappedReport().not_read.slice(0, 2) }));
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(document.querySelector("[data-warning-line] p")?.textContent).toBe("Data not complete: 2 sources not read");
    expect(document.querySelectorAll("[data-not-read-list] li")).toHaveLength(2);
  });

  it("never prints None for a section the cap cut short", async () => {
    render(cappedReport({ capped_text: "more than 1,000, not all included" }));
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(section("Rejected")?.querySelectorAll("[data-row]")).toHaveLength(0);
    expect(section("Rejected")?.textContent).not.toContain("None");
  });

  it("prints the rejected count it lists even when no account was read", async () => {
    const base = issuesReport();
    render({
      ...base,
      summary: { open: 0, critical: 0, high: 0, worth_a_look: 0, accounts_read: 0, accounts_total: 4, rejected_count: 2 },
      sections: { act_now: [], worth_a_look: [], rejected: base.sections.rejected },
    });
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(section("Rejected")?.querySelectorAll("[data-row]")).toHaveLength(2);
    expect(document.querySelector('[data-summary] [data-number="Rejected"] dd')?.textContent).toBe("2");
  });

  it("prints a search with markup in it as text", async () => {
    render(issuesReport({ filters: { q: '<img src=x onerror="alert(1)">' } }), "/aws/issues/report?q=%3Cimg%20src%3Dx%3E&print=1");
    await screen.findByRole("heading", { name: "AWS issues" });
    expect(document.querySelector("[data-filters]")?.textContent).toContain('Search “<img src=x onerror="alert(1)">”');
    expect(document.querySelector("img")).toBeNull();
  });
});
