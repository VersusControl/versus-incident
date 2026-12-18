// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError, type AwsIssueDetail } from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { AwsIssuePage } from "./AwsIssuePage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView } from "../shared/estateFixtures";
import { issue, issueDetail } from "./issuesFixtures";

const access = vi.hoisted(() => ({ permissions: null as string[] | null }));
const map = vi.hoisted(() => ({ fail: false }));

vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({
    loading: false,
    session: { data: access.permissions === null ? undefined : { roles: ["custom"], permissions: access.permissions } },
  }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      awsIssue: vi.fn(),
      awsCoverage: vi.fn(),
      awsIssueAcknowledge: vi.fn(),
      awsIssueReject: vi.fn(),
      awsIssueReopen: vi.fn(),
      awsSettings: vi.fn(),
      awsTopology: vi.fn(),
    },
  };
});

vi.mock("@/lib/clipboard", () => ({ copyText: vi.fn(async () => true) }));

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

// The map itself is the Topology page's; here only what it is given matters.
vi.mock("../topology/FocusMap", () => ({
  FocusMap: ({ refId, nodes }: { refId: string; nodes: unknown[] }) => {
    if (map.fail) throw new Error("the map could not draw");
    return <div data-focus-map={refId} data-nodes={nodes.length} />;
  },
}));

const OWNER = "arn:aws:eks:eu-west-1:111122223333:cluster/prod-eks";

beforeEach(() => {
  access.permissions = null;
  map.fail = false;
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.mocked(api.awsTopology).mockResolvedValue({
    enabled: true,
    level: "focus",
    ref: OWNER,
    nodes: [{ id: OWNER, kind: "resource", name: "prod-eks" }],
    links: [],
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = (id = "iss-1") => renderAwsPage(<AwsIssuePage />, `/aws/issues/${id}`, "/aws/issues/:id");

describe("AWS issue page — connector off, no account, issue missing", () => {
  it("shows the connector-off card and reads no issue", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ enabled: false, summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    page();
    await waitFor(() => expect(document.querySelector("[data-aws-off]")).toBeTruthy());
    expect(api.awsIssue).not.toHaveBeenCalled();
  });

  it("shows the no-accounts card and reads no issue", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    page();
    await waitFor(() => expect(document.querySelector("[data-empty]")?.textContent).toContain("No AWS account is connected."));
    expect(api.awsIssue).not.toHaveBeenCalled();
  });

  it("says the issue is not kept, with a link to all issues, when the answer has no issue", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue({ enabled: true } as AwsIssueDetail);
    page();
    const card = await waitFor(() => {
      const el = document.querySelector("[data-issue-not-found]");
      if (!el) throw new Error("not-found card not rendered");
      return el as HTMLElement;
    });
    expect(within(card).getByRole("link", { name: "All issues ›" }).getAttribute("href")).toBe("/aws/issues");
    expect(document.querySelector("[data-aws-off]")).toBeNull();
  });
});

describe("AWS issue page — coverage cannot be read", () => {
  it.each([
    ["refused", 403],
    ["failed", 500],
  ])("shows the issue when the coverage read is %s", async (_why, status) => {
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(status, "coverage"));
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelector("[data-aws-off]")).toBeNull();
    expect(document.querySelector("[data-loading]")).toBeNull();
  });
});

describe("AWS issue page", () => {
  it("fails only the Impact card when the map cannot be shown, and tries again", async () => {
    map.fail = true;
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
      page();
      const failed = await screen.findByText(/The map could not be loaded/);
      expect(failed.closest("[data-map-failed]")?.getAttribute("role")).toBe("alert");
      // The rest of the issue still shows.
      expect(screen.getByRole("heading", { name: "Cluster API for prod-eks is open to the internet" })).toBeTruthy();
      expect(document.querySelector("[data-command]")).not.toBeNull();
      expect(screen.queryByTestId("error-boundary")).toBeNull();
      map.fail = false;
      fireEvent.click(within(failed).getByRole("button", { name: "Try again" }));
      await waitFor(() => expect(document.querySelector("[data-focus-map]")?.getAttribute("data-focus-map")).toBe(OWNER));
      expect(document.querySelector("[data-map-failed]")).toBeNull();
    } finally {
      errors.mockRestore();
    }
  });

  it("shows the evidence chain, the likely cause, the steps, the impact and the activity", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(api.awsIssue).toHaveBeenCalledWith("iss-1");
    expect([...document.querySelectorAll("[data-where] > span")].map((e) => e.textContent)).toEqual(["111122223333", "eu-west-1", "cluster prod-eks", "existed when first read"]);
    const evidence = [...document.querySelectorAll("[data-evidence]")].map((e) => [e.getAttribute("data-evidence"), e.textContent]);
    expect(evidence.map(([s]) => s)).toEqual(["proven", "assumed", "not_read"]);
    expect(evidence[1][1]).toContain("Assumed");
    expect(evidence[2][1]).toContain("Needs a support plan");
    expect(evidence[2][1]).toContain("Not read");
    expect(document.querySelector("[data-no-cause]")?.textContent).toBe("It existed when first read, so there is no start to look before.");
    // The command is text, kept exactly, and Copy copies exactly that string.
    const cmd = issue().steps?.[0].command ?? "";
    expect(document.querySelector("[data-command] pre")?.textContent).toBe(cmd);
    fireEvent.click(screen.getByRole("button", { name: "Copy command" }));
    await waitFor(() => expect(copyText).toHaveBeenCalledWith(cmd));
    expect(screen.getByText(/EKS › Clusters › prod-eks/)).toBeTruthy();
    // Impact is the Topology focus on the issue's owner.
    await waitFor(() => expect(document.querySelector("[data-focus-map]")?.getAttribute("data-focus-map")).toBe(OWNER));
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ level: "focus", account: "111122223333", ref: OWNER, hops: 1 }));
    expect(screen.getByRole("link", { name: "Open in Topology ›" }).getAttribute("href")).toBe(
      `/aws/topology?level=focus&account=111122223333&ref=${encodeURIComponent(OWNER)}`,
    );
    // Activity: newest first.
    const events = [...document.querySelectorAll("[data-event]")].map((e) => e.getAttribute("data-event"));
    expect(events).toEqual(["reread", "opened"]);
    expect(document.querySelector('[data-event="reread"]')?.textContent).toContain("Read again, still open");
  });

  it("lays the two columns out as one row whose last cards fill it, with Activity scrolling inside", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    const columns = document.querySelector("[data-issue-columns]") as HTMLElement;
    // One column on a phone; two side by side from the wide breakpoint, stretched to one height.
    expect(columns.className).toContain("grid");
    expect(columns.className).toContain("lg:grid-cols-");
    expect(columns.className).not.toMatch(/items-(start|end|center)/);
    const [left, right] = [...columns.children] as HTMLElement[];
    expect(left.getAttribute("data-column")).toBe("left");
    expect(right.getAttribute("data-column")).toBe("right");
    for (const col of [left, right]) expect(col.className).toMatch(/\bflex-col\b/);
    // Each column's last card takes what is left.
    expect((left.lastElementChild as HTMLElement).getAttribute("data-section")).toBe("what-to-do");
    expect((left.lastElementChild as HTMLElement).className).toContain("lg:flex-1");
    const activity = right.lastElementChild as HTMLElement;
    expect(activity.getAttribute("data-section")).toBe("activity");
    // Activity has no height of its own on a wide screen, so it never makes the row taller; its list scrolls.
    expect(activity.className).toContain("lg:flex-1");
    expect(activity.className).toContain("lg:basis-0");
    expect(activity.className).toContain("lg:overflow-hidden");
    const scroller = activity.querySelector("[data-activity-scroll]") as HTMLElement;
    expect(scroller.className).toContain("overflow-y-auto");
    // The scrolling list is reached by keyboard.
    expect(scroller.tabIndex).toBe(0);
    expect(scroller.getAttribute("aria-label")).toBe("Activity events");
  });

  it("shows the newest 8 events, and the rest behind Show all", async () => {
    const base = issueDetail();
    const events = Array.from({ length: 23 }, (_, n) => ({
      issue_id: base.issue.id,
      seq: n + 1,
      at: new Date(Date.UTC(2026, 10, 1, 9, n)).toISOString(),
      kind: n % 2 ? "acknowledged" : "reread",
      actor: "evaluator",
    }));
    vi.mocked(api.awsIssue).mockResolvedValue({ ...base, events });
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    const shown = () => [...document.querySelectorAll("[data-event] time")].map((t) => t.getAttribute("datetime"));
    expect(shown()).toEqual(events.slice(-8).reverse().map((e) => e.at));
    const all = screen.getByRole("button", { name: "Show all 23" });
    expect(all.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(all);
    expect(shown()).toHaveLength(23);
    expect(all.getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Show fewer" }));
    expect(shown()).toHaveLength(8);
  });

  it("has no Show all with 8 events or fewer", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelectorAll("[data-event]")).toHaveLength(2);
    expect(document.querySelector("[data-activity-all]")).toBeNull();
  });

  it("shows the likely cause when one was found, with the way into Changes", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({ cause: { status: "found", text: "Service checkout updated to task definition :42", actor: "github-actions-deploy", at: "2026-11-25T13:58:00Z" } }),
    );
    page();
    const cause = await waitFor(() => {
      const el = document.querySelector("[data-cause]");
      if (!el) throw new Error("no cause yet");
      return el;
    });
    expect(cause.textContent).toContain("Service checkout updated to task definition :42 by github-actions-deploy");
    expect(screen.getByRole("link", { name: "Open in Changes ›" })).toBeTruthy();
  });

  it("offers Acknowledge and Reject only with the issues write permission", async () => {
    access.permissions = ["infrastructure:view"];
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    const { unmount } = page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(screen.queryByRole("button", { name: "Acknowledge" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reject…" })).toBeNull();
    unmount();

    access.permissions = ["infrastructure:view", "infrastructure:issues:write"];
    vi.mocked(api.awsIssueAcknowledge).mockResolvedValue({ issue: issue({ state: "acknowledged" }) });
    page();
    fireEvent.click(await screen.findByRole("button", { name: "Acknowledge" }));
    await waitFor(() => expect(api.awsIssueAcknowledge).toHaveBeenCalledWith("iss-1"));
    expect(screen.getByRole("button", { name: "Reject…" })).toBeTruthy();
  });

  it("hides Reopen on a rejected issue without the permission, but still says who, when and why", async () => {
    access.permissions = ["infrastructure:view"];
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({ state: "rejected", rejection: { reason: "Behind the VPN", by: "admin@local", at: "2026-11-25T14:20:00Z" } }),
    );
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelector("[data-rejection]")?.textContent).toBe("Rejected by admin@local on 2026-11-25: Behind the VPN");
    expect(screen.queryByRole("button", { name: "Reopen" })).toBeNull();
  });

  it("checks the reason and the review date before rejecting", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsIssueReject).mockResolvedValue({
      issue: issue({ state: "rejected", rejection: { reason: "Behind the VPN allowlist", by: "admin@local", at: "2026-11-25T14:20:00Z" } }),
    });
    page();
    fireEvent.click(await screen.findByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    const reason = within(dialog).getByLabelText("Why doesn’t this apply?");
    const review = within(dialog).getByLabelText("Review on");
    const submit = () => fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    const error = () => dialog.querySelector("[data-reason-error]")?.textContent;

    // The line under an empty date says how long the rejection lasts.
    expect(dialog.textContent).toContain("Without a date it stays rejected until its evidence changes or its severity rises.");

    submit();
    expect(error()).toBe("Write at least 3 characters");
    fireEvent.change(reason, { target: { value: "x".repeat(501) } });
    expect(dialog.querySelector("[data-reason-count]")?.textContent).toBe("501/500");
    submit();
    expect(error()).toBe("Keep it to 500 characters");
    fireEvent.change(reason, { target: { value: "Behind the‮ VPN" } });
    submit();
    expect(error()).toBe("Remove hidden or control characters");
    fireEvent.change(reason, { target: { value: "Behind the VPN allowlist" } });
    fireEvent.change(review, { target: { value: "2020-01-01" } });
    submit();
    expect(within(dialog).getByText("Pick a day after today")).toBeTruthy();
    // A write would start on a later tick; let it, then check none did.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(api.awsIssueReject).not.toHaveBeenCalled();

    fireEvent.change(review, { target: { value: "" } });
    // The page reads the issue again after the write.
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({ state: "rejected", rejection: { reason: "Behind the VPN allowlist", by: "admin@local", at: "2026-11-25T14:20:00Z" } }),
    );
    submit();
    await waitFor(() => expect(api.awsIssueReject).toHaveBeenCalledWith("iss-1", { reason: "Behind the VPN allowlist", review_on: undefined }));
    expect(api.awsIssueReject).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() =>
      expect(document.querySelector("[data-rejection]")?.textContent).toBe("Rejected by admin@local on 2026-11-25: Behind the VPN allowlist"),
    );
    expect(screen.getByRole("button", { name: "Reopen" })).toBeTruthy();
  });

  it("sends a valid review date and shows a refusal in the server's words", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsIssueReject).mockRejectedValue(
      new ApiError(409, "conflict", { error: "the issue changed; read it again", code: "conflict" }),
    );
    page();
    fireEvent.click(await screen.findByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "Reporting copy" } });
    fireEvent.change(within(dialog).getByLabelText("Review on"), { target: { value: "2099-01-15" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(api.awsIssueReject).toHaveBeenCalledWith("iss-1", { reason: "Reporting copy", review_on: "2099-01-15" }));
    expect((await within(dialog).findByRole("alert")).textContent).toBe("the issue changed; read it again");
  });

  it("renders a rejection reason with markup as text", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail(
        { state: "rejected", rejection: { reason: "<img src=x onerror=alert(1)> on purpose", by: "bob@example.com", at: "2026-11-24T10:00:00Z", review_on: "2027-01-15" } },
        {
          events: [
            { issue_id: "iss-1", seq: 3, at: "2026-11-24T10:00:00Z", kind: "rejected", actor: "bob@example.com", detail: "<img src=x onerror=alert(1)> on purpose" },
          ],
        },
      ),
    );
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelector("img")).toBeNull();
    expect(document.querySelector("[data-rejection]")?.textContent).toBe(
      "Rejected by bob@example.com on 2026-11-24: <img src=x onerror=alert(1)> on purpose Review on 2027-01-15",
    );
    // The review date is its own part, set apart by space: no dot anywhere on the page.
    expect(document.querySelector("[data-review-on]")?.textContent).toBe("Review on 2027-01-15");
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
    expect(document.querySelector('[data-event="rejected"]')?.textContent).toContain("Rejected by bob@example.com, 2026-11-24");
  });

  it("reads the issue again when a write is refused because it changed", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsIssueAcknowledge).mockRejectedValue(new ApiError(409, "not open", { error: "the issue is not open", code: "not_open" }));
    page();
    fireEvent.click(await screen.findByRole("button", { name: "Acknowledge" }));
    await waitFor(() => expect(api.awsIssue).toHaveBeenCalledTimes(2));
    await screen.findByText("the issue is not open");
  });

  it("reads the issue again when a reject is refused because it changed", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsIssueReject).mockRejectedValue(new ApiError(409, "already", { error: "the issue is already rejected", code: "already_rejected" }));
    page();
    fireEvent.click(await screen.findByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "Reporting copy" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(api.awsIssue).toHaveBeenCalledTimes(2));
  });

  it("uses the server's place words and account name", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail({ where: "the account", account_name: "prod" }));
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect([...document.querySelectorAll("[data-where] > span")].map((e) => e.textContent)).toEqual(["prod", "eu-west-1", "the account", "existed when first read"]);
  });

  it("draws the target-health strip from the evidence and keeps each target out of the evidence list", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({
        evidence: [
          { text: "2 of 2 targets unhealthy", status: "proven", source: "target_health" },
          { text: "Behind load balancer k8s-ingest (internal)", status: "proven", source: "elbv2" },
          { text: "10.4.42.17:9000", status: "proven", reason: "Target.FailedHealthChecks", source: "target_health:unhealthy" },
          { text: "10.4.42.18:9000", status: "proven", reason: "Target.FailedHealthChecks", source: "target_health:unhealthy" },
        ],
      }),
    );
    page();
    await screen.findByRole("heading", { name: "Target health" });
    expect(document.querySelectorAll("[data-target]")).toHaveLength(2);
    expect(document.querySelectorAll("[data-evidence]")).toHaveLength(2);
    expect(document.querySelector('[data-section="evidence"]')?.textContent).not.toContain("10.4.42.17");
  });

  it("draws no target-health strip when no evidence names a target", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    await screen.findByRole("heading", { name: "Evidence" });
    expect(screen.queryByRole("heading", { name: "Target health" })).toBeNull();
  });

  it("renders an exposure issue's proven and assumed evidence and its console-only steps", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({
        rule: "internet-path-sensitive-port",
        kind: "security",
        severity: "high",
        title: "Port 5432 on db-proxy is reachable from the internet",
        evidence: [
          { text: "Public address 203.0.113.10 on the instance", status: "proven", source: "ec2" },
          { text: "Route to an internet gateway in the main route table", status: "proven", source: "vpc" },
          { text: "Network ACL allows the port", status: "assumed", reason: "path not fully proven: the rule names a prefix list", source: "network-acls" },
        ],
        steps: [
          { text: "Narrow the inbound rules that let the internet in", console: "EC2 › Security groups › sg-0abc › Inbound rules" },
          { text: "Remove the listener on port 5432, or limit who may reach it", console: "EC2 › Load balancers › db-nlb › Listeners" },
        ],
      }),
    );
    page();
    await screen.findByRole("heading", { name: "Port 5432 on db-proxy is reachable from the internet" });
    const ev = [...document.querySelectorAll("[data-evidence]")];
    expect(ev.map((e) => e.getAttribute("data-evidence"))).toEqual(["proven", "proven", "assumed"]);
    expect(ev[2].textContent).toContain("path not fully proven: the rule names a prefix list");
    expect(ev[2].textContent).toContain("Assumed");
    // Console fallbacks: the path as text, and nothing to copy.
    expect(document.querySelectorAll("[data-step]")).toHaveLength(2);
    expect(document.querySelector("[data-command]")).toBeNull();
    expect(screen.queryByRole("button", { name: "Copy command" })).toBeNull();
    expect(document.querySelector('[data-section="what-to-do"]')?.textContent).toContain("Console: EC2 › Load balancers › db-nlb › Listeners");
  });

  describe("a detached-volumes issue", () => {
    const volumes = (cost: { text: string; status: "proven" | "assumed"; reason?: string; source: string }) =>
      issueDetail({
        rule: "detached-volumes",
        kind: "reliability",
        severity: "medium",
        owner: "volumes/eu-west-1/data-eks",
        title: "501 volumes left behind by cluster data-eks, 22 TB, not encrypted",
        evidence: [
          { text: "501 volumes in eu-west-1 with status available, 22 TB in all", status: "proven", source: "ebs-volumes" },
          { text: "Encryption: not encrypted", status: "proven", source: "ebs-volumes" },
          cost,
        ],
        steps: [
          {
            text: "List the volumes",
            console: "EC2 › Elastic Block Store › Volumes (filter: Volume state = Available)",
            command: "aws ec2 describe-volumes --region 'eu-west-1' --filters Name=status,Values=available --output text",
          },
        ],
      });
    const costItem = () => [...document.querySelectorAll("[data-evidence]")].find((e) => e.textContent?.includes("Monthly cost")) as HTMLElement;

    it("shows the monthly cost when every volume is priced", async () => {
      vi.mocked(api.awsIssue).mockResolvedValue(volumes({ text: "Monthly cost: about US$1840 (Cost Optimization Hub)", status: "proven", source: "finops" }));
      page();
      await screen.findByRole("heading", { name: "501 volumes left behind by cluster data-eks, 22 TB, not encrypted" });
      expect(costItem().getAttribute("data-evidence")).toBe("proven");
      expect(costItem().textContent).toContain("Monthly cost: about US$1840 (Cost Optimization Hub)");
      expect(costItem().textContent).toContain("Proven");
      // An account-wide owner key: no single resource to draw.
      expect(api.awsTopology).not.toHaveBeenCalled();
      expect(document.querySelector("[data-command] pre")?.textContent).toContain("describe-volumes");
    });

    it("shows a lower bound when only some volumes are priced", async () => {
      vi.mocked(api.awsIssue).mockResolvedValue(
        volumes({
          text: "Monthly cost: at least US$910 for 240 of the 501 volumes (Cost Optimization Hub); the rest not known",
          status: "proven",
          source: "finops",
        }),
      );
      page();
      await screen.findByRole("heading", { name: "501 volumes left behind by cluster data-eks, 22 TB, not encrypted" });
      expect(costItem().textContent).toContain("at least US$910 for 240 of the 501 volumes (Cost Optimization Hub); the rest not known");
      expect(costItem().textContent).not.toContain("about US$");
    });

    it("says the cost is not known, as assumed with its reason, never as $0", async () => {
      vi.mocked(api.awsIssue).mockResolvedValue(
        volumes({
          text: "Monthly cost: not known; Cost Optimization Hub has no estimate for these volumes",
          status: "assumed",
          reason: "cost not known",
          source: "finops",
        }),
      );
      page();
      await screen.findByRole("heading", { name: "501 volumes left behind by cluster data-eks, 22 TB, not encrypted" });
      expect(costItem().getAttribute("data-evidence")).toBe("assumed");
      expect(costItem().textContent).toContain("Monthly cost: not known; Cost Optimization Hub has no estimate for these volumes");
      expect(costItem().textContent).toContain("cost not known");
      expect(document.querySelector('[data-section="evidence"]')?.textContent).not.toMatch(/\$0\b/);
    });
  });

  it("says a resource the topology does not hold is not in it yet, not that it was not read", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsTopology).mockRejectedValue(new ApiError(404, "not found", { error: "resource not found", code: "not_found" }));
    page();
    await screen.findByText("Not in the topology yet: this resource is not on the map");
    expect(document.querySelector('[data-section="impact"] [data-not-read]')).toBeNull();
    expect(document.querySelector('[data-section="impact"]')?.textContent).not.toContain("Not read");
  });

  it("names evidence sources and the rule in activity in words, never by their codes", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail(
        {
          evidence: [
            { text: "2 of 2 targets unhealthy", status: "proven", source: "target_health" },
            { text: "Behind load balancer k8s-ingest (internal)", status: "proven", source: "elbv2" },
            { text: "Monthly cost: not known", status: "assumed", reason: "cost not known", source: "finops" },
          ],
        },
        { events: [{ issue_id: "iss-1", seq: 1, at: "2026-11-24T09:00:00Z", kind: "opened", actor: "evaluator", detail: "found by rule target-group-unhealthy" }] },
      ),
    );
    page();
    await screen.findByRole("heading", { name: "Evidence" });
    const evidence = document.querySelector('[data-section="evidence"]')?.textContent ?? "";
    expect(evidence).toContain("Target health");
    expect(evidence).toContain("Load balancers");
    expect(evidence).toContain("FinOps (Cost Optimization Hub), cost not known");
    for (const code of ["target_health", "elbv2", "finops"]) expect(evidence).not.toContain(code);
    const activity = document.querySelector('[data-section="activity"]')?.textContent ?? "";
    expect(activity).toContain("Opened, found by rule Target group with no healthy targets");
    expect(activity).not.toContain("target-group-unhealthy");
  });

  it("says an administrator rejected it when the actor is the open-source gateway caller", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail(
        { state: "rejected", rejection: { reason: "On purpose", by: "gateway", at: "2026-11-30T10:00:00Z" } },
        { events: [{ issue_id: "iss-1", seq: 2, at: "2026-11-30T10:00:00Z", kind: "rejected", actor: "gateway", detail: "On purpose" }] },
      ),
    );
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelector("[data-rejection]")?.textContent).toBe("Rejected by an administrator on 2026-11-30: On purpose");
    expect(document.querySelector('[data-event="rejected"]')?.textContent).toContain("Rejected by an administrator, 2026-11-30");
    expect(document.body.textContent).not.toMatch(/by gateway/);
  });

  it("keeps the title on its own row, apart from the state and actions", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    page();
    const title = await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    const row = title.closest("[data-title-row]") as HTMLElement;
    expect(row.className).toContain("basis-full");
    expect(row.querySelector("[data-actions]")).toBeNull();
    expect(row.querySelector("[data-state]")).toBeNull();
  });

  it("keeps each Region name whole in the title, the where line and the evidence", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(
      issueDetail({
        rule: "guardduty-off",
        title: "GuardDuty turned off in eu-south-2",
        region: "eu-south-2",
        evidence: [{ text: "Detector in us-gov-west-1 and eu-south-2 is disabled", status: "proven", source: "guardduty" }],
      }),
    );
    page();
    const title = await screen.findByRole("heading", { name: "GuardDuty turned off in eu-south-2" });
    const whole = (el: Element | null) =>
      [...(el?.querySelectorAll("[data-region]") ?? [])].map((r) => [r.textContent, r.className.includes("whitespace-nowrap")]);
    expect(whole(title)).toEqual([["eu-south-2", true]]);
    expect(whole(document.querySelector("[data-where]"))).toEqual([["eu-south-2", true]]);
    expect(whole(document.querySelector("[data-evidence]"))).toEqual([
      ["us-gov-west-1", true],
      ["eu-south-2", true],
    ]);
    expect(document.querySelector("[data-evidence]")?.textContent).toContain("Detector in us-gov-west-1 and eu-south-2 is disabled");
  });

  it("does not draw a map for an issue on the whole account", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail({ owner: "account:111122223333", region: undefined }));
    page();
    await screen.findByText("This issue covers the whole account, so there is no single resource to draw.");
    expect(api.awsTopology).not.toHaveBeenCalled();
  });

  it("says the map was not read when the topology read fails, never that nothing is affected", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail());
    vi.mocked(api.awsTopology).mockRejectedValue(new ApiError(500, "boom"));
    page();
    await screen.findByText("Not read: the map around this resource could not be read");
  });

  it("says when its data could not be confirmed", async () => {
    vi.mocked(api.awsIssue).mockResolvedValue(issueDetail({ confirm: "cant_confirm" }));
    page();
    await screen.findByRole("heading", { name: "Cluster API for prod-eks is open to the internet" });
    expect(document.querySelector("[data-cant-confirm]")).not.toBeNull();
  });

  it("says an issue that is gone is no longer kept", async () => {
    vi.mocked(api.awsIssue).mockRejectedValue(new ApiError(404, "issue not found", { error: "issue not found", code: "not_found" }));
    page("gone");
    await waitFor(() => expect(document.querySelector("[data-issue-not-found]")).not.toBeNull());
  });
});
