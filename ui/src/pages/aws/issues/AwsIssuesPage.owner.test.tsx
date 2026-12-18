// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { api, ApiError, awsIssuesQueryString } from "@/lib/api";
import { AwsIssuesPage } from "./AwsIssuesPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { PROD, issuesPage } from "./issuesFixtures";

// The Issues page narrowed to one resource: the owner filter from the
// Resources page's "View all" link.

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsIssues: vi.fn(), awsSettings: vi.fn() } };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

const ARN = "arn:aws:ecs:eu-west-1:333344445555:service/prod/payments-api";

beforeEach(() => {
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = (path: string) => renderAwsPage(<AwsIssuesPage />, path, "/aws/issues");

function location(): URLSearchParams {
  return new URLSearchParams((screen.getByTestId("location").textContent ?? "").split("?")[1] ?? "");
}

function lastCall() {
  const calls = vi.mocked(api.awsIssues).mock.calls;
  return calls[calls.length - 1][0] ?? {};
}

describe("AWS Issues: one resource's issues", () => {
  it("asks for exactly the owner the URL names, with no substring search", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page(`/aws/issues?account=${PROD}&owner=${encodeURIComponent(ARN)}`);
    await waitFor(() => expect(lastCall().owner).toBe(ARN));
    expect(lastCall().account).toBe(PROD);
    expect(lastCall().q).toBeUndefined();
    const qs = new URLSearchParams(awsIssuesQueryString(lastCall()).slice(1));
    expect(qs.get("owner")).toBe(ARN);
    expect(qs.has("q")).toBe(false);
  });

  it("shows the owner as a removable chip with the short ID, the full ARN in its tooltip, and clears it", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page(`/aws/issues?account=${PROD}&owner=${encodeURIComponent(ARN)}`);
    const chip = await waitFor(() => {
      const el = document.querySelector("[data-owner-filter]");
      if (!el) throw new Error("no owner chip");
      return el as HTMLElement;
    });
    expect(chip.textContent).toContain("payments-api");
    expect(chip.textContent).not.toContain("arn:aws");
    expect(chip.querySelector("[title]")?.getAttribute("title")).toBe(ARN);
    fireEvent.click(screen.getByRole("button", { name: `Remove filter ${ARN}` }));
    await waitFor(() => expect(location().has("owner")).toBe(false));
    expect(location().get("account")).toBe(PROD);
    await waitFor(() => expect(lastCall().owner).toBeUndefined());
    expect(document.querySelector("[data-owner-filter]")).toBeNull();
  });

  it("drops an owner the server refuses and says so plainly", async () => {
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.owner) throw new ApiError(400, "invalid", { code: "invalid_owner" });
      return issuesPage();
    });
    page(`/aws/issues?owner=${encodeURIComponent("not-an-arn")}`);
    await waitFor(() => expect(location().has("owner")).toBe(false));
    expect(await screen.findByText("That resource filter could not be used. Showing all issues.")).toBeTruthy();
    // Asked once: a refused filter is not retried.
    expect(vi.mocked(api.awsIssues).mock.calls.filter((c) => c[0]?.owner).length).toBe(1);
  });

  it("keeps the owner on another refused filter, showing the usual error", async () => {
    vi.mocked(api.awsIssues).mockRejectedValue(new ApiError(400, "invalid", { code: "invalid_filter" }));
    page(`/aws/issues?owner=${encodeURIComponent(ARN)}&severity=high`);
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalled());
    expect(await screen.findByText(/Couldn't load AWS Issues/)).toBeTruthy();
    expect(location().get("owner")).toBe(ARN);
    expect(screen.queryByText("That resource filter could not be used. Showing all issues.")).toBeNull();
  });
});
