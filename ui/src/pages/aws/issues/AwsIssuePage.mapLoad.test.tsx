// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, screen } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { AwsIssuePage } from "./AwsIssuePage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView } from "../shared/estateFixtures";
import { issueDetail } from "./issuesFixtures";

// The map's code fails to load: the issue page still shows, and only its
// Impact card says the map could not be loaded.

vi.mock("@/lib/useEffectiveRole", () => ({ useEffectiveRole: () => ({ loading: false, session: { data: undefined } }) }));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsIssue: vi.fn(), awsCoverage: vi.fn(), awsSettings: vi.fn(), awsTopology: vi.fn() } };
});

vi.mock("@/components/TopBar", () => ({ TopBar: ({ title }: { title: string }) => <h1>{title}</h1> }));

vi.mock("../topology/FocusMap", () => {
  throw new Error("the map module failed to load");
});

const OWNER = "arn:aws:eks:eu-west-1:111122223333:cluster/prod-eks";

beforeEach(() => {
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.mocked(api.awsTopology).mockResolvedValue({ enabled: true, level: "focus", ref: OWNER, nodes: [{ id: OWNER, kind: "resource", name: "prod-eks" }], links: [] });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("shows the issue with a failed map card when the map's code does not load", async () => {
  const errors = vi.spyOn(console, "error").mockImplementation(() => {});
  try {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    renderAwsPage(<AwsIssuePage />, "/aws/issues/iss-1", "/aws/issues/:id");
    expect(await screen.findByText(/The map could not be loaded/)).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Cluster API for prod-eks is open to the internet" })).toBeTruthy();
    expect(screen.queryByTestId("error-boundary")).toBeNull();
  } finally {
    errors.mockRestore();
  }
});
