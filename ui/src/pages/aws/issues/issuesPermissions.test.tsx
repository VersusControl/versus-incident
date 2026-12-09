// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, screen } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { AwsIssuesPage } from "./AwsIssuesPage";
import { AwsIssuePage } from "./AwsIssuePage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView } from "../shared/estateFixtures";
import { issueDetail, issuesPage, rejectedIssues } from "./issuesFixtures";

// Who sees the write buttons, per role, on the queue and on one issue.
// Acknowledge, Reject (single and bulk) and Reopen need
// infrastructure:issues:write; a session that lists no permissions (the
// open-source gateway) hides nothing, and nothing shows while the session
// is still loading.

const who = vi.hoisted(() => ({
  loading: false,
  session: undefined as { roles?: string[]; permissions?: string[] } | undefined,
}));

vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({ loading: who.loading, session: { data: who.session } }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: { ...actual.api, awsIssues: vi.fn(), awsIssue: vi.fn(), awsCoverage: vi.fn(), awsSettings: vi.fn(), awsTopology: vi.fn() },
  };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

vi.mock("../topology/FocusMap", () => ({ FocusMap: () => <div data-focus-map /> }));

beforeEach(() => {
  who.loading = false;
  who.session = undefined;
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.mocked(api.awsTopology).mockRejectedValue(new ApiError(404, "not found"));
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const WRITE = "infrastructure:issues:write";
const VIEW = "infrastructure:view";

const ROLES: Array<[string, { loading?: boolean; session?: { roles?: string[]; permissions?: string[] } }, boolean]> = [
  ["the open-source gateway session (no permissions listed)", { session: undefined }, true],
  ["a session whose grants could not be read (no roles, no permissions)", { session: { roles: [], permissions: [] } }, true],
  ["Enterprise owner", { session: { roles: ["owner"], permissions: [VIEW, WRITE, "incidents:view"] } }, true],
  ["Enterprise admin", { session: { roles: ["admin"], permissions: [VIEW, WRITE] } }, true],
  ["Enterprise responder", { session: { roles: ["responder"], permissions: [VIEW, "incidents:view", "incidents:write"] } }, false],
  ["a viewer with no permissions", { session: { roles: ["viewer"], permissions: [] } }, false],
  ["a role with a look-alike permission", { session: { roles: ["custom"], permissions: [VIEW, "infrastructure:issues:read", "infrastructure:issues:writer"] } }, false],
  ["any role while the session is loading", { loading: true, session: { roles: ["admin"], permissions: [VIEW, WRITE] } }, false],
];

describe.each(ROLES)("issues write buttons for %s", (_, role, shown) => {
  beforeEach(() => {
    who.loading = role.loading ?? false;
    who.session = role.session;
  });

  it(`${shown ? "shows" : "hides"} the bulk checkboxes on the Open tab`, async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    renderAwsPage(<AwsIssuesPage />, "/aws/issues", "/aws/issues");
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(document.querySelectorAll("[data-select]")).toHaveLength(shown ? 3 : 0);
    expect(screen.queryAllByRole("checkbox", { name: "Select all listed issues" })).toHaveLength(shown ? 1 : 0);
  });

  it(`${shown ? "shows" : "hides"} Reopen on the Rejected tab, and always shows who rejected and why`, async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    renderAwsPage(<AwsIssuesPage />, "/aws/issues?tab=rejected", "/aws/issues");
    await screen.findByText("Bucket northwind-public-assets is public");
    expect(screen.queryAllByRole("button", { name: "Reopen" })).toHaveLength(shown ? 2 : 0);
    expect(document.querySelector("[data-rejected-line]")?.textContent).toContain("rejected by admin@local");
  });

  it(`${shown ? "shows" : "hides"} Acknowledge and Reject on an open issue`, async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    renderAwsPage(<AwsIssuePage />, "/aws/issues/iss-1", "/aws/issues/:id");
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(screen.queryAllByRole("button", { name: "Acknowledge" })).toHaveLength(shown ? 1 : 0);
    expect(screen.queryAllByRole("button", { name: "Reject…" })).toHaveLength(shown ? 1 : 0);
  });

  it(`${shown ? "shows" : "hides"} Reopen on a rejected issue`, async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({ state: "rejected", rejection: { reason: "On purpose", by: "admin@local", at: "2026-11-24T10:00:00Z" } }),
    );
    renderAwsPage(<AwsIssuePage />, "/aws/issues/iss-1", "/aws/issues/:id");
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(screen.queryAllByRole("button", { name: "Reopen" })).toHaveLength(shown ? 1 : 0);
    expect(document.querySelector("[data-rejection]")?.textContent).toContain("Rejected by admin@local on 2026-11-24: On purpose");
  });
});

describe("issues write buttons by the issue's state, with the write permission", () => {
  it.each([
    ["open", ["Acknowledge", "Reject…"]],
    ["regressed", ["Acknowledge", "Reject…"]],
    ["acknowledged", ["Reject…"]],
    ["rejected", ["Reopen"]],
    ["resolved", []],
  ] as const)("a %s issue offers %j", async (state, want) => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail(state === "rejected" ? { state, rejection: { reason: "On purpose", by: "a", at: "2026-11-24T10:00:00Z" } } : { state }),
    );
    renderAwsPage(<AwsIssuePage />, "/aws/issues/iss-1", "/aws/issues/:id");
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    const actions = document.querySelector("[data-actions]");
    expect(Array.from(actions?.querySelectorAll("button") ?? [], (b) => b.textContent)).toEqual(want);
  });
});
