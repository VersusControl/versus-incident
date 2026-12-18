// @vitest-environment jsdom
import "./flowTestEnv";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { AwsTopologyPage } from "./AwsTopologyPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { awsAccount, awsSettings } from "../awsFixtures";
import { accountsTopology, correction, DATA, focusTopology, groupsTopology, NETWORK, PLATFORM, PROD, TG, ungroupedTopology, UNKNOWN } from "../shared/estateFixtures";
import type { TopologyQuery } from "@/lib/awsEstate";
import userEvent from "@testing-library/user-event";
import { ACCOUNTS_READABLE_ZOOM, canvasHeight, DRAWER_WIDTH, FIT_PAD, freeCorner, layoutAccounts, layoutFocus, openingViewport, ORG_FRAME, pickLayout, READABLE_ZOOM } from "./layout";
import { mapHeight } from "./useMapView";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      awsTopology: vi.fn(),
      awsSettings: vi.fn(),
      awsGroupCorrections: vi.fn(),
      saveAwsGroupCorrection: vi.fn(),
      deleteAwsGroupCorrection: vi.fn(),
      saveAwsAccountLabel: vi.fn(),
      awsTopologySearch: vi.fn(),
    },
  };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

beforeEach(() => {
  // jsdom has no scrolling; the dropdown scrolls its active option into view.
  Element.prototype.scrollIntoView = vi.fn();
  vi.mocked(api.awsSettings).mockResolvedValue(
    awsSettings({
      accounts: [
        awsAccount({ account_id: NETWORK, display_name: "network" }),
        awsAccount({ account_id: PROD, display_name: "prod" }),
        awsAccount({ account_id: PLATFORM, display_name: "platform" }),
        awsAccount({ account_id: DATA, display_name: "data" }),
      ],
    }),
  );
  vi.mocked(api.awsGroupCorrections).mockResolvedValue({ enabled: true, corrections: [] });
  vi.mocked(api.saveAwsGroupCorrection).mockResolvedValue({ correction: correction() });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = (path = "/aws/topology") => renderAwsPage(<AwsTopologyPage />, path, "/aws/topology");
const location = () => screen.getByTestId("location").textContent ?? "";

/** Waits for an element that matches `selector`. */
function found(selector: string): Promise<HTMLElement> {
  return waitFor(() => {
    const el = document.querySelector(selector);
    if (!el) throw new Error(`no ${selector}`);
    return el as HTMLElement;
  });
}

/** Answers the Groups level, and the Ungrouped group the panel reads its Move list from. */
function groupsAnswer(view = groupsTopology()) {
  return async (q: TopologyQuery) => {
    if (q.group === "ungrouped") return ungroupedTopology();
    if (q.group) {
      // An opened group: its members.
      return {
        ...view,
        group: q.group,
        nodes: [{ id: "arn:aws:s3:::checkout-assets", kind: "resource" as const, name: "checkout-assets", account: PROD, type: "s3:bucket", group: q.group }],
        links: [],
      };
    }
    return view;
  };
}

const SEL = encodeURIComponent(`group:${PROD}/tag:app=checkout`);

describe("AWS Topology, Accounts level", () => {
  it("draws every account and marks links seen from one side in amber dashes", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page();
    await screen.findByText("Organization");
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ level: undefined, lens: ["network", "identity", "data"] }));
    // data's one-side trust to an outside account is one line to the Other accounts column.
    const trust = document.querySelector(`[data-link="account:${DATA}>column:other-accounts"]`) as SVGGElement;
    expect(trust.getAttribute("data-sides")).toBe("one");
    expect(trust.getAttribute("class")).toContain("text-sev-warn");
    expect(trust.querySelector("path")?.getAttribute("stroke-dasharray")).toBe("6 4");
    expect(trust.querySelector("title")?.textContent).toContain("Role trust 2");
    const both = [...document.querySelectorAll("[data-link]")].find((e) =>
      [`account:${PLATFORM}>account:${PROD}`, `account:${PROD}>account:${PLATFORM}`].includes(e.getAttribute("data-link") ?? ""),
    ) as SVGGElement;
    expect(both.getAttribute("data-sides")).toBe("both");
    expect(both.querySelector("path")?.getAttribute("stroke-dasharray")).toBeNull();
    expect(both.querySelector("title")?.textContent).toContain("DNS 12");
    const policy = [...document.querySelectorAll("[data-link]")].find((e) =>
      [`account:${PROD}>account:${DATA}`, `account:${DATA}>account:${PROD}`].includes(e.getAttribute("data-link") ?? ""),
    ) as SVGGElement;
    expect(policy.getAttribute("data-kind")).toBe("may_access");
    expect(policy.querySelector("path")?.getAttribute("stroke-dasharray")).toBe("2 4");
    expect(document.querySelector(`[data-account-card="${NETWORK}"]`)?.textContent).toContain("Hub");
  });

  it("gives every card a handle on each side, so every line in the layout is drawn", async () => {
    const v = accountsTopology();
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    // A measured card reads its handles from the page: one missing and no line can attach to it.
    const cards = [...document.querySelectorAll(".react-flow__node-card")];
    expect(cards.length).toBeGreaterThan(0);
    for (const c of cards) {
      const id = c.getAttribute("data-id");
      expect(c.querySelectorAll(".react-flow__handle.target"), `${id} target`).toHaveLength(1);
      expect(c.querySelectorAll(".react-flow__handle.source"), `${id} source`).toHaveLength(1);
    }
    for (const f of document.querySelectorAll(".react-flow__node-frame")) expect(f.querySelectorAll(".react-flow__handle.target")).toHaveLength(1);
    // Every line of the layout is on the page, and each references ends that exist.
    const plan = layoutAccounts(v.nodes, v.links);
    const drawn = [...document.querySelectorAll("[data-link]")].map((e) => e.getAttribute("data-link"));
    expect(drawn.sort()).toEqual(plan.edges.map((e) => `${e.from}>${e.to}`).sort());
    const ids = new Set([...document.querySelectorAll(".react-flow__node")].map((n) => n.getAttribute("data-id")));
    for (const e of plan.edges) {
      expect(ids.has(e.from), e.from).toBe(true);
      expect(ids.has(e.to), e.to).toBe(true);
    }
  });

  it("shows other accounts, the far end and the same-organization account apart from the connected ones", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page();
    await screen.findByText("Organization");
    expect(document.querySelector("[data-far]")?.textContent).toContain("Load balancers we cannot read");
    const same = document.querySelector('[data-label="same_org"]') as HTMLElement;
    expect(within(same).getByRole("link", { name: "Connect ›" })).toBeTruthy();
    const unknown = document.querySelector(`[data-account-card="${UNKNOWN}"]`) as HTMLElement;
    expect(unknown.textContent).toContain("Unknown");
    expect(within(unknown).getByRole("button", { name: "Label this account" })).toBeTruthy();
    // Topology has no summary card and says nothing about coverage.
    expect(document.querySelector("[data-summary-card]")).toBeNull();
    expect(document.querySelector("[data-warning-line]")).toBeNull();
  });

  it("labels an unknown account as known", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    vi.mocked(api.saveAwsAccountLabel).mockResolvedValue({ label: { account_id: UNKNOWN, label: "known", name: "Vendor X", created_at: "" } });
    page();
    await screen.findByText("Organization");
    const card = document.querySelector(`[data-account-card="${UNKNOWN}"]`) as HTMLElement;
    await waitFor(() => expect((within(card).getByRole("button", { name: "Label this account" }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(within(card).getByRole("button", { name: "Label this account" }));
    fireEvent.change(within(card).getByRole("textbox"), { target: { value: "Vendor X" } });
    fireEvent.click(within(card).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.saveAwsAccountLabel).toHaveBeenCalledWith(UNKNOWN, { label: "known", name: "Vendor X" }));
  });

  it("opens an account's groups from its card", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page();
    await screen.findByText("Organization");
    fireEvent.click(document.querySelector(`[data-account-card="${PROD}"]`) as HTMLElement);
    await waitFor(() => expect(location()).toContain(`level=groups&account=${PROD}`));
  });

  it("draws the level the server picked for one account", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page();
    expect(await screen.findByText("checkout")).toBeTruthy();
    expect(document.querySelector('[data-level="groups"]')).not.toBeNull();
  });

  it("reads an account that could not be read as not read, never as 0 resources", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "not_read", not_read_reason: "access denied", resources: undefined, open_issues: undefined } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    const card = document.querySelector(`[data-account-card="${DATA}"]`) as HTMLElement;
    expect(card.getAttribute("data-state")).toBe("not_read");
    expect(card.className).toContain("border-dashed");
    expect(card.textContent).toContain("Not read: access denied");
    expect(card.textContent).not.toContain("0 resources");
  });

  it("reads a capped account count as N+ and a partial, uncapped one as exact", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === PROD ? { ...n, resources_capped: true } : n.account === DATA ? { ...n, read: "partial" } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    expect(document.querySelector(`[data-account-card="${PROD}"]`)?.textContent).toContain("1,200+ resources");
    expect(document.querySelector(`[data-account-card="${DATA}"]`)?.textContent).toContain("900 resources");
    expect(document.querySelector(`[data-account-card="${DATA}"]`)?.textContent).not.toContain("900+");
  });

  it("lists a capped account's resources and open issues as N+, as the map does", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "partial", open_issues: 3, resources_capped: true, open_issues_capped: true } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page("/aws/topology?level=accounts&view=list");
    await waitFor(() => expect(document.querySelectorAll("tbody tr").length).toBeGreaterThan(0));
    const rows = Array.from(document.querySelectorAll("tbody tr")).map((tr) => Array.from(tr.querySelectorAll("td")).map((td) => td.textContent ?? ""));
    const cells = rows.find((r) => r[0].startsWith("data")) ?? [];
    expect(cells).toContain("900+");
    expect(cells).toContain("3+");
  });

  it("names a capped account's problem dot as a lower bound, matching its 3+", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "partial", open_issues: 3, open_issues_capped: true, act_now: 0 } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    const dot = document.querySelector(`[data-account-card="${DATA}"] [data-problem]`) as HTMLElement;
    expect(dot.getAttribute("aria-label")).toBe("at least 3 open issues");
  });

  it("keeps a partly read account's open issues exact unless the server capped them", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "partial", open_issues: 3 } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    const card = document.querySelector(`[data-account-card="${DATA}"]`)?.textContent ?? "";
    expect(card).toContain("3 open issues");
    expect(card).not.toContain("3+");
  });

  it("lays out account cards and link labels with no dot between their parts", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "partial", not_read_reason: "access denied" } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page();
    await screen.findByText("Organization");
    expect(document.querySelector(`[data-account-card="${NETWORK}"]`)?.textContent).toContain("transit gateway, 500 resources");
    const map = document.querySelector("main") ?? document.body;
    expect(map.textContent).not.toMatch(/[·•∙]/);
    for (const t of map.querySelectorAll("[title], title")) expect(t.getAttribute("title") ?? t.textContent).not.toMatch(/[·•∙]/);
  });

  it("keeps 40 accounts with long names in their cards", async () => {
    const long = "production-workloads-eu-west-1-payments-and-checkout-platform";
    const nodes = Array.from({ length: 40 }, (_, i) => {
      const id = String(100000000000 + i);
      return { id: `account:${id}`, kind: "account" as const, name: i === 0 ? long : `account-${i}`, account: id, label: "connected" as const, read: "read" as const, resources: i };
    });
    vi.mocked(api.awsTopology).mockResolvedValue({ ...accountsTopology(), nodes, links: [] });
    page();
    await screen.findByText("Connected accounts");
    expect(document.querySelectorAll("[data-account-card]")).toHaveLength(40);
    // A long name wraps to two lines before it is cut, and keeps its whole text in the hover title.
    expect(screen.getByText(long).className).toContain("line-clamp-2");
    expect(screen.getByText(long).getAttribute("title")).toContain(long);
  });
});

describe("AWS Topology, Groups level", () => {
  it("draws the groups with the rule that made each, and Ungrouped as its own card", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    expect(document.querySelector('[data-group="tag:app=checkout"] [data-rule]')?.textContent).toBe("tag app");
    expect(document.querySelector('[data-group="eks:prod-eks/ns:search"] [data-rule]')?.textContent).toBe("namespace search");
    const ungrouped = document.querySelector('[data-group="ungrouped"]') as HTMLElement;
    expect(ungrouped.textContent).toContain("39%");
    expect(ungrouped.textContent).toContain("volumes 212");
    expect(document.querySelector(`[data-pill="account:${PLATFORM}"]`)?.textContent).toContain("platform");
  });

  it("lays out group cards with no dot between their parts", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    const map = document.querySelector("main") ?? document.body;
    expect(map.textContent).not.toMatch(/[·•∙]/);
    for (const t of map.querySelectorAll("[title], title")) expect(t.getAttribute("title") ?? t.textContent).not.toMatch(/[·•∙]/);
  });

  it("opens one group's resources", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    fireEvent.click(within(document.querySelector('[data-group="tag:app=checkout"]') as HTMLElement).getByRole("button", { name: "Open ›" }));
    await waitFor(() => expect(location()).toContain("group=tag%3Aapp%3Dcheckout"));
    await waitFor(() => expect(api.awsTopology).toHaveBeenLastCalledWith(expect.objectContaining({ level: "groups", account: PROD, group: "tag:app=checkout" })));
  });

  it("opens the side panel of a group", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    fireEvent.click(screen.getByRole("button", { name: "checkout" }));
    const panel = await found('[data-group-panel="tag:app=checkout"]');
    expect(within(panel).getByRole("button", { name: "Rename" })).toBeTruthy();
    expect(within(panel).getByRole("button", { name: "Merge with" })).toBeTruthy();
  });

  async function renameTo(name: string) {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&sel=${SEL}`);
    const panel = await found("[data-group-panel]");
    const rename = within(panel).getByRole("button", { name: "Rename" }) as HTMLButtonElement;
    await waitFor(() => expect(rename.disabled).toBe(false));
    fireEvent.click(rename);
    fireEvent.change(within(panel).getByRole("textbox", { name: "Group name" }), { target: { value: name } });
    fireEvent.click(within(panel).getByRole("button", { name: "Save" }));
    return panel;
  }

  it("saves a rename from the correction it started from", async () => {
    await renameTo("Checkout");
    await waitFor(() =>
      expect(api.saveAwsGroupCorrection).toHaveBeenCalledWith({
        account_id: PROD,
        kind: "rename",
        group_id: "tag:app=checkout",
        name: "Checkout",
        target_group_id: undefined,
      }),
    );
  });

  it("sends the created_at it read, and maps the server's 409 to a reload", async () => {
    const read = correction({ name: "Shop", created_at: "2026-11-25T10:00:00Z" });
    vi.mocked(api.awsGroupCorrections).mockResolvedValue({ enabled: true, corrections: [read] });
    vi.mocked(api.saveAwsGroupCorrection).mockRejectedValue(new ApiError(409, "changed by someone else; reload", { code: "correction_conflict" }));
    const panel = await renameTo("Checkout");
    await waitFor(() =>
      expect(api.saveAwsGroupCorrection).toHaveBeenCalledWith(expect.objectContaining({ kind: "rename", expected_created_at: "2026-11-25T10:00:00Z" })),
    );
    const alert = await within(panel).findByRole("alert");
    expect(alert.textContent).toContain("Changed by someone else");
    expect(within(alert).getByRole("button", { name: "Reload" })).toBeTruthy();
  });

  it("names another 409 as a failure, not a conflict", async () => {
    vi.mocked(api.saveAwsGroupCorrection).mockRejectedValue(new ApiError(409, "inherited", { code: "correction_inherited" }));
    const panel = await renameTo("Checkout");
    await within(panel).findByRole("alert");
    expect(panel.querySelector("[data-conflict]")).toBeNull();
    expect(panel.querySelector("[data-failure]")?.textContent).toBe("inherited");
  });

  it("refuses a rename when someone else changed the group since, and asks for a reload", async () => {
    vi.mocked(api.awsGroupCorrections)
      .mockResolvedValueOnce({ enabled: true, corrections: [] })
      .mockResolvedValue({ enabled: true, corrections: [correction({ name: "Shop", created_at: "2026-11-26T09:00:00Z" })] });
    const panel = await renameTo("Checkout");
    const alert = await within(panel).findByRole("alert");
    expect(alert.textContent).toContain("Changed by someone else");
    expect(api.saveAwsGroupCorrection).not.toHaveBeenCalled();
    fireEvent.click(within(alert).getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(panel.querySelector("[data-conflict]")).toBeNull());
  });

  it("shows the same reload when the server refuses the write as a conflict", async () => {
    vi.mocked(api.saveAwsGroupCorrection).mockRejectedValue(new ApiError(409, "conflict", { code: "correction_conflict" }));
    const panel = await renameTo("Checkout");
    expect((await within(panel).findByRole("alert")).textContent).toContain("Changed by someone else");
  });

  it("names the correction limit as a failure, not a conflict", async () => {
    vi.mocked(api.saveAwsGroupCorrection).mockRejectedValue(
      new ApiError(409, "this account holds the most corrections allowed; delete one first", { code: "correction_limit" }),
    );
    const panel = await renameTo("Checkout");
    const alert = await within(panel).findByRole("alert");
    expect(alert.textContent).toContain("most corrections allowed");
    expect(panel.querySelector("[data-conflict]")).toBeNull();
  });

  it("lists corrections that no longer match, never applied to another group", async () => {
    vi.mocked(api.awsGroupCorrections).mockResolvedValue({
      enabled: true,
      corrections: [correction({ group_id: "prefix:shop-", name: "Shop", status: "no_longer_matches" })],
    });
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&sel=${SEL}`);
    const list = await found("[data-no-longer-matches]");
    expect(list.textContent).toContain("Rename prefix:shop- to Shop");
    expect(list.textContent).toContain("No longer matches");
  });

  it("moves an ungrouped resource into the selected group", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&sel=${SEL}`);
    const panel = await found("[data-group-panel]");
    const picker = within(panel).getByRole("button", { name: "Resource to move" }) as HTMLButtonElement;
    await waitFor(() => expect(picker.disabled).toBe(false));
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByRole("option", { name: /checkout-receipts/ }));
    fireEvent.click(within(panel).getByRole("button", { name: "Move" }));
    await waitFor(() =>
      expect(api.saveAwsGroupCorrection).toHaveBeenCalledWith(
        expect.objectContaining({ kind: "move", member_arn: "arn:aws:s3:::checkout-receipts", target_group_id: "tag:app=checkout" }),
      ),
    );
  });

  it("reads an account whose resources were not read as not read", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue({
      ...groupsTopology(),
      nodes: [{ id: `account:${PROD}`, kind: "account", name: "prod", account: PROD, label: "connected", read: "not_read", not_read_reason: "access denied" }],
      links: [],
    });
    page(`/aws/topology?level=groups&account=${PROD}`);
    const note = await screen.findByText("Not read: access denied");
    expect(note.getAttribute("data-not-read")).toBe("true");
  });

  it("reads a group whose count was not read as not read", async () => {
    const v = groupsTopology();
    v.nodes = v.nodes.map((n) => (n.group === "stack:baseline" ? { ...n, resources: undefined } : n));
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer(v));
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    expect(document.querySelector('[data-group="stack:baseline"]')?.textContent).toContain("Resources not read");
  });

  it("says an account holds nothing only when it was read", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue({ ...groupsTopology(), nodes: [], links: [] });
    page(`/aws/topology?level=groups&account=${PROD}`);
    expect(await screen.findByText("No resources in this account")).toBeTruthy();
  });

  it("lists the groups in the list view", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&view=list`);
    await screen.findByText("checkout");
    expect(document.querySelector("[data-list]")).not.toBeNull();
    expect(document.querySelector("[data-canvas]")).toBeNull();
  });

  it("opens the first account's groups from an old link without one", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page("/aws/topology?level=groups");
    await screen.findByText("checkout");
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ level: "groups", account: NETWORK }));
  });
});

describe("AWS Topology, Focus level", () => {
  it("draws the resource in the middle with its hops and the far end", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    expect(document.querySelector("[data-root]")?.textContent).toContain("checkout-web");
    expect(document.querySelector("[data-dangling]")?.className).toContain("border-dashed");
    expect(document.querySelector('[data-link="far-lb>dns"]')?.getAttribute("data-sides")).toBe("one");
    expect(document.querySelector('[data-link="cdn>lb"] path')?.getAttribute("stroke-dasharray")).toBe("6 4");
    const panel = document.querySelector("[data-focus-panel]") as HTMLElement;
    expect(panel.querySelector('[data-health="critical"]')?.textContent).toContain("0 of 4 targets healthy");
    // A neighbour the fan-out cap left out is counted, never dropped silently.
    expect(document.querySelector("[data-hidden]")?.textContent).toBe("2 more resources not drawn");
  });

  it("lays out each node's type and place as separate parts, with no dot", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const root = document.querySelector("[data-root]") as HTMLElement;
    const parts = Array.from(root.querySelectorAll("[data-node-parts] > span")).map((e) => e.textContent);
    expect(parts.length).toBeGreaterThan(1);
    // Every node FocusMap draws, root and neighbours, in text and tooltip.
    const nodes = Array.from(document.querySelectorAll("[data-node]"));
    expect(nodes.length).toBeGreaterThan(1);
    for (const n of nodes) {
      expect(n.textContent).not.toMatch(/[·•∙]/);
      for (const t of n.querySelectorAll("[title]")) expect(t.getAttribute("title")).not.toMatch(/[·•∙]/);
    }
  });

  it("asks for more hops from the server", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    fireEvent.click(within(screen.getByRole("group", { name: "Hops" })).getByRole("button", { name: "3" }));
    await waitFor(() => expect(api.awsTopology).toHaveBeenLastCalledWith(expect.objectContaining({ level: "focus", hops: 3, ref: TG })));
  });

  it("marks a resource whose policy was not read, never as clear", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const ecr = document.querySelector('[data-node="ecr"]') as HTMLElement;
    expect(ecr.className).toContain("border-dashed");
    expect(ecr.textContent).toContain("not read");
    fireEvent.click(ecr);
    const panel = await found('[data-focus-panel="ecr"]');
    const notRead = [...panel.querySelectorAll("[data-not-read]")].map((e) => e.textContent);
    expect(notRead).toEqual(["Not read: access denied", "policy", "Not assessed"]);
    expect(panel.querySelector("[data-health]")).toBeNull();
  });

  it("asks for a resource before drawing anything", async () => {
    page("/aws/topology?level=focus");
    expect(await screen.findByText("Open a resource from a group or an issue to see what it connects to.")).toBeTruthy();
    expect(api.awsTopology).not.toHaveBeenCalled();
  });

  it("names a resource that is gone from the stored reads", async () => {
    vi.mocked(api.awsTopology).mockRejectedValue(new ApiError(404, "not in the stored reads", { code: "not_found" }));
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    expect(await screen.findByText(/Not in the stored reads/)).toBeTruthy();
  });
});

describe("AWS Topology states", () => {
  it("shows the narrower-scope hint and draws nothing when there are too many nodes", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue({
      ...groupsTopology(),
      nodes: [],
      links: [],
      too_many: true,
      node_count: 1840,
      hint: { text: "Too many groups to draw at once; search for a resource and focus on it.", level: "focus", hops: 1 },
    });
    page(`/aws/topology?level=groups&account=${PROD}`);
    const box = await found("[data-too-many]");
    expect(box.textContent).toContain("More than 1,840 to draw at once");
    expect(box.textContent).toContain("Too many groups to draw at once");
    expect(document.querySelector("[data-canvas]")).toBeNull();
  });

  it("offers the largest hop count that fits a focus view", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue({ ...focusTopology(), hops: 3, nodes: [], links: [], too_many: true, node_count: 300, hint: { text: "Fewer hops fit.", level: "focus", hops: 1 } });
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}&hops=3`);
    const box = await found("[data-too-many]");
    expect(document.querySelector("[data-canvas]")).toBeNull();
    fireEvent.click(within(box).getByRole("button", { name: "Show 1 hop" }));
    await waitFor(() => expect(location()).toContain("hops=1"));
  });

  it("shows a loading card first, then an error with a retry", async () => {
    vi.mocked(api.awsTopology).mockRejectedValue(new ApiError(500, "boom"));
    page();
    expect(document.querySelector(".sk")).not.toBeNull();
    expect(await screen.findByText(/Couldn't load AWS Topology/)).toBeTruthy();
  });

  it("offers to connect an account when none is connected", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue({ ...accountsTopology(), nodes: [], links: [] });
    page("/aws/topology?level=accounts");
    expect(await screen.findByText("No AWS account is connected.")).toBeTruthy();
  });
});

describe("AWS Topology, wired fields", () => {
  it("colours account cards by tier: critical with an Act-now issue, warning otherwise", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page();
    await screen.findByText("Organization");
    const platform = document.querySelector(`[data-account-card="${PLATFORM}"] [data-tier]`) as HTMLElement;
    expect(platform.getAttribute("data-tier")).toBe("act_now");
    expect(platform.className).toContain("text-sev-critical");
    const network = document.querySelector(`[data-account-card="${NETWORK}"] [data-tier]`) as HTMLElement;
    expect(network.getAttribute("data-tier")).toBe("worth_a_look");
    expect(network.className).toContain("text-sev-warning-text");
    expect(document.querySelector(`[data-account-card="${NETWORK}"]`)?.textContent).toContain("transit gateway");
  });

  it("colours group cards by tier and reads a capped tier as N+", async () => {
    const v = groupsTopology();
    v.nodes = v.nodes.map((n) => (n.group === "tag:service=payments" ? { ...n, act_now: 0, worth_a_look: 3, worth_a_look_capped: true } : n));
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer(v));
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    const act = document.querySelector('[data-group="tag:app=checkout"] [data-tier]') as HTMLElement;
    expect(act.textContent).toBe("1 act now");
    expect(act.className).toContain("text-sev-critical");
    const worth = document.querySelector('[data-group="eks:prod-eks"] [data-tier]') as HTMLElement;
    expect(worth.textContent).toBe("1 worth a look");
    expect(worth.className).toContain("text-sev-warning-text");
    expect(document.querySelector('[data-group="tag:service=payments"] [data-tier]')?.textContent).toBe("3+ worth a look");
  });

  it("shows the health states, never green, with not read dashed", async () => {
    const states = [
      ["critical", "text-sev-critical"],
      ["warning", "text-sev-warn"],
      ["ok", "text-ink-100"],
      ["none", "text-ink-200"],
      ["unknown", "text-ink-300"],
    ] as const;
    for (const [state, tone] of states) {
      const v = focusTopology();
      v.nodes = v.nodes.map((n) => (n.id === TG ? { ...n, health: { state, summary: `health ${state}` } } : n));
      vi.mocked(api.awsTopology).mockResolvedValue(v);
      page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
      const health = await found(`[data-health="${state}"]`);
      expect(health.querySelector("span")?.className, state).toBe(tone);
      expect(health.innerHTML, state).not.toMatch(/sev-ok|green/);
      cleanup();
    }
    const v = focusTopology();
    v.nodes = v.nodes.map((n) => (n.id === TG ? { ...n, health: { state: "not_read", summary: "access denied" } } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    const panel = await found("[data-focus-panel]");
    expect(panel.querySelector("[data-health]")).toBeNull();
    const dashed = panel.querySelector("[data-not-read]") as HTMLElement;
    expect(dashed.textContent).toBe("Not read: access denied");
    expect(dashed.className).toContain("border-dashed");
  });

  it("names a clear resource with nothing to check without a number or colour", async () => {
    const v = focusTopology();
    v.nodes = v.nodes.map((n) => (n.id === TG ? { ...n, health: { state: "none" }, top_issue: undefined, open_issues: 0 } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    expect((await found('[data-health="none"]')).textContent).toBe("Nothing to check");
    expect(document.querySelector("[data-open-issues]")?.textContent).toBe("0");
  });

  it("shows the top issue and its likely cause", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    const panel = await found("[data-focus-panel]");
    expect(panel.querySelector("[data-top-issue]")?.textContent).toBe("checkout-web target group has no healthy targets");
    expect(panel.textContent).toContain("High, act now");
    expect(within(panel).getByRole("link", { name: "Open ›" }).getAttribute("href")).toBe("/aws/issues?id=iss-3");
    expect(panel.querySelector("[data-likely-cause]")?.textContent).toContain("task definition :42");
    const root = [...document.querySelectorAll("[data-node]")].find((e) => e.getAttribute("data-node") === TG) as HTMLElement;
    expect(root.querySelector("[data-problem]")?.className).toContain("bg-sev-critical");
  });
});

describe("AWS Topology scope", () => {
  it("asks for the Accounts level over every account, never Groups over two or more", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    for (const [q] of vi.mocked(api.awsTopology).mock.calls) {
      expect(q.level === "groups" && !q.account).toBe(false);
    }
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ level: "accounts", account: undefined }));
  });

  it("opens one account's groups from the Accounts picker, and every account again from All", async () => {
    vi.mocked(api.awsTopology).mockImplementation(async (q) => (q.level === "accounts" || !q.level ? accountsTopology() : groupsAnswer()(q)));
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    fireEvent.click(screen.getByRole("button", { name: /^Accounts: / }));
    fireEvent.mouseDown(await screen.findByRole("option", { name: /^prod/ }));
    await waitFor(() => expect(location()).toContain(`level=groups&account=${PROD}`));
    await waitFor(() => expect(api.awsTopology).toHaveBeenLastCalledWith(expect.objectContaining({ level: "groups", account: PROD })));
    fireEvent.click(screen.getByRole("button", { name: /^Accounts: / }));
    fireEvent.mouseDown(await screen.findByRole("option", { name: /^All/ }));
    await waitFor(() => expect(api.awsTopology).toHaveBeenLastCalledWith(expect.objectContaining({ level: "accounts", account: undefined })));
  });

  it("lists the Regions holding resources, not Settings' Regions, and keeps a selected Region listed", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsTopology).mockResolvedValue({ ...accountsTopology(), regions: ["ap-south-1"] });
    page("/aws/topology?level=accounts&region=sa-east-1");
    await screen.findByText("Organization");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["2 regions", "ap-south-1 Mumbai", "sa-east-1 São Paulo"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("never offers global or unknown, which the topology cannot be read for, even if the server lists them", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsTopology).mockResolvedValue({ ...accountsTopology(), regions: ["ap-south-1", "global", "unknown"] });
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["1 region", "ap-south-1 Mumbai"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("labels the Region picker All, not 0 regions, before the first answer", async () => {
    vi.mocked(api.awsTopology).mockReturnValue(new Promise(() => {}));
    page("/aws/topology?level=accounts");
    await waitFor(() => expect(api.awsTopology).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("passes the Region to the topology", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page("/aws/topology?level=accounts&region=eu-west-1");
    await screen.findByText("Organization");
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ region: "eu-west-1" }));
  });

  it("opens Focus with the resource's own account when the link has none", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    expect(api.awsTopology).toHaveBeenCalledWith(expect.objectContaining({ level: "focus", account: PROD, ref: TG }));
  });
});

describe("AWS resource search", () => {
  it("opens Focus on the chosen resource", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    vi.mocked(api.awsTopologySearch).mockResolvedValue({
      enabled: true,
      capped: false,
      items: [{ ref: TG, name: "checkout-web", type: "elasticloadbalancing:targetgroup", service: "elbv2", account: PROD, region: "eu-west-1" }],
    });
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search resources" }), { target: { value: "checkout" } });
    fireEvent.submit(screen.getByRole("search"));
    const option = await screen.findByRole("option", { name: /checkout-web/ });
    expect(api.awsTopologySearch).toHaveBeenCalledWith({ q: "checkout", account: undefined, region: undefined });
    expect(document.querySelector("[data-search-capped]")).toBeNull();
    fireEvent.click(within(option).getByRole("button"));
    await waitFor(() => expect(location()).toContain(`level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}`));
  });

  it("says more than 20, refine when the server capped the results", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    vi.mocked(api.awsTopologySearch).mockResolvedValue({
      enabled: true,
      capped: true,
      items: Array.from({ length: 20 }, (_, i) => ({ ref: `r${i}`, name: `checkout-${i}`, type: "s3:bucket", service: "s3", account: PROD, region: "eu-west-1" })),
    });
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search resources" }), { target: { value: "checkout" } });
    fireEvent.submit(screen.getByRole("search"));
    expect((await found("[data-search-capped]")).textContent).toBe("More than 20, refine");
    expect(screen.getAllByRole("option")).toHaveLength(20);
  });

  it("does not search with fewer than two characters", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search resources" }), { target: { value: "c" } });
    fireEvent.submit(screen.getByRole("search"));
    expect(api.awsTopologySearch).not.toHaveBeenCalled();
  });
});

describe("AWS Topology Focus details", () => {
  it("marks the node the likely cause changed, and shows the last change", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const cause = document.querySelectorAll("[data-likely-cause]");
    const marked = [...cause].filter((e) => e.hasAttribute("data-node"));
    expect(marked.map((e) => e.getAttribute("data-node"))).toEqual(["td"]);
    expect(marked[0].textContent).toContain("Likely cause");
    const last = document.querySelector("[data-focus-panel] [data-last-change]") as HTMLElement;
    expect(last.textContent).toContain("Service checkout updated to task definition :42");
    expect(last.textContent).toContain("by github-actions-deploy");
  });

  it("says no change in the last day only when that is certain", async () => {
    const v = focusTopology();
    v.nodes = v.nodes.map((n) => (n.id === TG ? { ...n, last_change: undefined, last_change_known: true } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    expect((await found('[data-last-change="none"]')).textContent).toBe("No change in the last day");
  });

  it("reads an unknown last change as not read, never as no change", async () => {
    const v = focusTopology();
    v.nodes = v.nodes.map((n) => (n.id === TG ? { ...n, last_change: undefined, last_change_known: false } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    const panel = await found("[data-focus-panel]");
    expect([...panel.querySelectorAll("[data-not-read]")].map((e) => e.textContent)).toContain("Last change not read");
    expect(panel.textContent).not.toContain("No change");
    expect(panel.querySelector("[data-last-change]")).toBeNull();
  });

  it("names the accounts a link was seen from", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    expect((await found("[data-seen-from]")).textContent).toBe("prod, platform, both sides read");
  });

  it("labels Focus links in the mock-up words", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const label = (from: string, to: string) =>
      [...document.querySelectorAll("[data-link]")].find((e) => e.getAttribute("data-link") === `${from}>${to}`)?.getAttribute("data-label");
    expect(label("dns", TG)).toBe("Alias record");
    expect(label("lb", TG)).toBe("Listener rule");
    expect(label("cdn", "lb")).toBe("Origin hostname matches");
  });
});

describe("AWS Topology, Ungrouped moves and causes not drawn", () => {
  it("moves a grouped resource to Ungrouped", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&sel=${SEL}`);
    const section = await found("[data-move-to-ungrouped]");
    const picker = within(section).getByRole("button", { name: "Resource to move to Ungrouped" }) as HTMLButtonElement;
    await waitFor(() => expect(picker.disabled).toBe(false));
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByRole("option", { name: "checkout-assets" }));
    fireEvent.click(within(section).getByRole("button", { name: "Move to Ungrouped" }));
    await waitFor(() =>
      expect(api.saveAwsGroupCorrection).toHaveBeenCalledWith(
        expect.objectContaining({ kind: "move", member_arn: "arn:aws:s3:::checkout-assets", target_group_id: "ungrouped" }),
      ),
    );
  });

  it("moves an ungrouped resource to a chosen group from the Ungrouped panel, which offers no rename or merge", async () => {
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
    page(`/aws/topology?level=groups&account=${PROD}&sel=${encodeURIComponent(`group:${PROD}/ungrouped`)}`);
    const panel = await found('[data-group-panel="ungrouped"]');
    expect(within(panel).queryByRole("button", { name: "Rename" })).toBeNull();
    expect(within(panel).queryByRole("button", { name: "Merge with" })).toBeNull();
    const picker = within(panel).getByRole("button", { name: "Resource to move" }) as HTMLButtonElement;
    await waitFor(() => expect(picker.disabled).toBe(false));
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByRole("option", { name: "checkout-receipts" }));
    fireEvent.click(within(panel).getByRole("button", { name: "Group to move to" }));
    fireEvent.mouseDown(await screen.findByRole("option", { name: "payments" }));
    fireEvent.click(within(panel).getByRole("button", { name: "Move" }));
    await waitFor(() =>
      expect(api.saveAwsGroupCorrection).toHaveBeenCalledWith(
        expect.objectContaining({ kind: "move", member_arn: "arn:aws:s3:::checkout-receipts", target_group_id: "tag:service=payments" }),
      ),
    );
  });

  it("keeps the likely cause in the panel only when its node is not drawn", async () => {
    const v = focusTopology();
    v.nodes = v.nodes.map((n) =>
      n.id === TG && n.top_issue ? { ...n, top_issue: { ...n.top_issue, cause_ref: "arn:aws:ecs:eu-west-1:333344445555:task-definition/other:7" } } : n,
    );
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    expect([...document.querySelectorAll("[data-node][data-likely-cause]")]).toHaveLength(0);
    expect(document.querySelector("[data-focus-panel] [data-likely-cause]")?.textContent).toContain("task definition :42");
  });

  it("draws no chip for an issue stored before causes had a ref", async () => {
    const v = focusTopology();
    v.nodes = v.nodes.map((n) => (n.id === TG && n.top_issue ? { ...n, top_issue: { ...n.top_issue, cause_ref: undefined } } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    expect([...document.querySelectorAll("[data-node][data-likely-cause]")]).toHaveLength(0);
  });
});

describe("AWS Topology group link words", () => {
  it("names a group link read by two calls with each count", async () => {
    const v = groupsTopology();
    v.links = v.links.map((l) =>
      l.from === `group:${PROD}/tag:app=checkout` && l.to === `group:${PROD}/stack:baseline`
        ? { ...l, count: 3, sources: { "kms:GetKeyPolicy": 2, "ecr:GetRepositoryPolicy": 1 } }
        : l,
    );
    vi.mocked(api.awsTopology).mockImplementation(groupsAnswer(v));
    page(`/aws/topology?level=groups&account=${PROD}`);
    await screen.findByText("checkout");
    const link = [...document.querySelectorAll("[data-link]")].find(
      (e) => e.getAttribute("data-link") === `group:${PROD}/tag:app=checkout>group:${PROD}/stack:baseline`,
    ) as Element;
    expect(link.getAttribute("data-label")).toBe("KMS key 2, ECR repository 1");
  });
});

/** The map's pan and zoom, read from React Flow's viewport transform. */
function viewport(): { x: number; y: number; zoom: number } {
  const t = (document.querySelector(".react-flow__viewport") as HTMLElement).style.transform;
  const [x, y, zoom] = (t.match(/-?\d+(\.\d+)?/g) ?? []).map(Number);
  return { x, y, zoom };
}

/** The Focus layout the page draws in a view `width` wide (0: jsdom's unmeasured width): left to right or top to bottom, whichever opens larger. */
function focusPlan(v: ReturnType<typeof focusTopology>, width: number) {
  return pickLayout([layoutFocus(v.nodes, v.links, TG), layoutFocus(v.nodes, v.links, TG, "TB")], { width: width || 960, height: mapHeight() });
}

/** Pretends every element is `w` px wide for the duration of `run`. */
async function atWidth(w: number, run: () => Promise<void>) {
  const width = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientWidth");
  Object.defineProperty(HTMLElement.prototype, "clientWidth", { configurable: true, get: () => w });
  try {
    await run();
  } finally {
    // jsdom defines clientWidth on Element, so the stand-in on HTMLElement is removed, not restored.
    if (width) Object.defineProperty(HTMLElement.prototype, "clientWidth", width);
    else delete (HTMLElement.prototype as { clientWidth?: number }).clientWidth;
  }
}

describe("AWS Topology view placement", () => {
  it("opens a Focus map too big to read whole at the readable zoom on its resource, and Fit all shows every card", async () => {
    const v = focusTopology();
    const plan = focusPlan(v, 520);
    await atWidth(520, async () => {
      vi.mocked(api.awsTopology).mockResolvedValue(v);
      page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}`);
      await screen.findByText("checkout:42");
      // The drawer is closed when the map opens.
      expect(document.querySelector("[data-focus-panel]")).toBeNull();
      const size = { width: 520, height: canvasHeight(plan, 520, mapHeight(), READABLE_ZOOM) };
      const at = openingViewport(plan, size, { readable: READABLE_ZOOM });
      expect(at.zoom).toBe(READABLE_ZOOM);
      await waitFor(() => expect(viewport()).toEqual(at));
      // The resource is in view, and the minimap shows the rest.
      const root = plan.boxes.get(TG)!;
      expect(root.x * at.zoom + at.x).toBeGreaterThanOrEqual(0);
      expect((root.x + root.w) * at.zoom + at.x).toBeLessThanOrEqual(size.width - FIT_PAD.right);
      // The minimap shows only where it covers no card at this view.
      const corner = freeCorner(plan, at, size, { w: 168, h: 112 });
      expect(Boolean(document.querySelector(".react-flow__minimap"))).toBe(corner !== null);
      if (corner) expect(document.querySelector(".react-flow__minimap")?.className).toContain(corner.replace("-", " "));
      // Fit all shows every card, whatever the zoom.
      fireEvent.click(within(screen.getByRole("group", { name: "Zoom" })).getByRole("button", { name: "Fit all cards in view" }));
      const all = openingViewport(plan, size);
      await waitFor(() => expect(viewport()).toEqual(all));
      for (const b of plan.boxes.values()) {
        expect(b.x * all.zoom + all.x, b.id).toBeGreaterThanOrEqual(0);
        expect((b.x + b.w) * all.zoom + all.x, b.id).toBeLessThanOrEqual(size.width - FIT_PAD.right + 1);
      }
      vi.mocked(api.awsTopology).mockResolvedValue({ ...v, hops: 3 });
      fireEvent.click(within(screen.getByRole("group", { name: "Hops" })).getByRole("button", { name: "3" }));
      await waitFor(() => expect(api.awsTopology).toHaveBeenLastCalledWith(expect.objectContaining({ hops: 3 })));
    });
  });

  it("opens the details drawer for a chosen card: named, focused, the card panned clear of it, and focus back on close", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    expect(document.querySelector("[data-drawer]")).toBeNull();
    // Zoomed in by hand, so the chosen card would sit under the drawer.
    const zoomGroup = screen.getByRole("group", { name: "Zoom" });
    for (let i = 0; i < 3; i++) fireEvent.click(within(zoomGroup).getByRole("button", { name: "Zoom in" }));
    await waitFor(() => expect(viewport().zoom).toBeGreaterThan(1.1));
    const card = document.querySelector('[data-node="svc"]') as HTMLButtonElement;
    card.focus();
    fireEvent.click(card);
    const dialog = await screen.findByRole("dialog", { name: "checkout, ECS service" });
    expect(dialog.querySelector('[data-focus-panel="svc"]')).not.toBeNull();
    // Focus moves into the drawer, and the minimap folds away while it is open.
    await waitFor(() => expect(document.activeElement).toBe(within(dialog).getByRole("button", { name: "Close details" })));
    expect(document.querySelector(".react-flow__minimap")).toBeNull();
    // The chosen card is panned (not zoomed) into the part of the map the drawer leaves visible.
    const plan = focusPlan(focusTopology(), 0);
    const b = plan.boxes.get("svc")!;
    await waitFor(() => {
      const v = viewport();
      expect(b.x * v.zoom + v.x).toBeGreaterThanOrEqual(0);
      expect((b.x + b.w) * v.zoom + v.x).toBeLessThanOrEqual(960 - DRAWER_WIDTH);
    });
    // The × closes it and focus returns to the card.
    fireEvent.click(within(dialog).getByRole("button", { name: "Close details" }));
    await waitFor(() => expect(document.querySelector("[data-drawer]")).toBeNull());
    expect(location()).not.toContain("sel=");
    expect(document.activeElement).toBe(document.querySelector('[data-node="svc"]'));
    // Escape closes it as well, focus back on the card.
    (document.querySelector('[data-node="svc"]') as HTMLButtonElement).focus();
    fireEvent.click(document.querySelector('[data-node="svc"]') as HTMLElement);
    await found("[data-drawer]");
    fireEvent.keyDown(document.activeElement as Element, { key: "Escape" });
    await waitFor(() => expect(document.querySelector("[data-drawer]")).toBeNull());
    expect(document.activeElement).toBe(document.querySelector('[data-node="svc"]'));
  });

  it("zooms by hand and fits the whole map from the Fit button", async () => {
    const v = focusTopology();
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const canvas = () => document.querySelector("[data-canvas]") as HTMLElement;
    const zoom = screen.getByRole("group", { name: "Zoom" });
    await waitFor(() => expect(Number(canvas().dataset.scale)).toBeGreaterThan(0));
    const before = Number(canvas().dataset.scale);
    fireEvent.click(within(zoom).getByRole("button", { name: "Zoom out" }));
    await waitFor(() => expect(Number(canvas().dataset.scale)).toBeLessThan(before));
    fireEvent.click(within(zoom).getByRole("button", { name: "Zoom in" }));
    fireEvent.click(within(zoom).getByRole("button", { name: "Zoom in" }));
    await waitFor(() => expect(Number(canvas().dataset.scale)).toBeGreaterThan(before));
    fireEvent.click(within(zoom).getByRole("button", { name: "Fit all cards in view" }));
    // Fit shows the whole map, not only the resource: the fallback view is 960 px wide.
    const plan = focusPlan(v, 0);
    const whole = openingViewport({ ...plan, center: undefined }, { width: 960, height: canvasHeight(plan, 0, mapHeight()) }, { minZoom: 0.01 });
    await waitFor(() => expect(viewport()).toEqual(whole));
  });

  it("opens a card's details with Enter from the keyboard", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const svc = document.querySelector('[data-node="svc"]') as HTMLButtonElement;
    expect(svc.tagName).toBe("BUTTON");
    svc.focus();
    await userEvent.keyboard("{Enter}");
    await waitFor(() => expect(location()).toContain("sel=svc"));
    expect(await found('[data-focus-panel="svc"]')).toBeTruthy();
  });

  it("shows a line's words on hover only, and its count when it bundles links", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(accountsTopology());
    page();
    await screen.findByText("Organization");
    expect(document.querySelector("[data-edge-label]")).toBeNull();
    // React Flow marks a line with no click handler inactive, and the browser then never hovers it.
    expect(document.querySelectorAll(".react-flow__edge.inactive")).toHaveLength(0);
    const line = document.querySelector("[data-link]") as SVGGElement;
    fireEvent.mouseEnter(line.closest(".react-flow__edge") as Element);
    const words = await found("[data-edge-label]");
    expect(words.textContent).toBe(line.getAttribute("data-label"));
    fireEvent.mouseLeave(line.closest(".react-flow__edge") as Element);
    await waitFor(() => expect(document.querySelector("[data-edge-label]")).toBeNull());
    for (const l of document.querySelectorAll("[data-link]")) {
      const count = Number(l.getAttribute("data-count"));
      expect(Boolean(l.querySelector("[data-count-badge]")), l.getAttribute("data-link") ?? "").toBe(count > 1);
    }
  });

  it("opens in the List view at phone width unless the Map is asked for", async () => {
    const before = window.matchMedia;
    Object.defineProperty(window, "matchMedia", { configurable: true, value: (q: string) => ({ matches: q.includes("max-width: 639px"), addEventListener: () => {}, removeEventListener: () => {} }) });
    try {
      vi.mocked(api.awsTopology).mockImplementation(groupsAnswer());
      page(`/aws/topology?level=groups&account=${PROD}`);
      await screen.findByText("checkout");
      expect(document.querySelector("[data-list]")).not.toBeNull();
      expect(document.querySelector("[data-canvas]")).toBeNull();
      fireEvent.click(within(screen.getByRole("group", { name: "View" })).getByRole("button", { name: "Map" }));
      await waitFor(() => expect(location()).toContain("view=map"));
      expect(await found("[data-canvas]")).toBeTruthy();
    } finally {
      Object.defineProperty(window, "matchMedia", { configurable: true, value: before });
    }
  });

  it("names a not-read account in plain words on the Accounts map", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "not_read", not_read_reason: "assume_role_failed" } : n));
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    const card = document.querySelector(`[data-account-card="${DATA}"]`) as HTMLElement;
    expect(card.textContent).toContain("Read role could not be assumed");
    expect(card.textContent).not.toContain("assume_role_failed");
  });

  it("shows an unknown account's whole ID, so two with one prefix stay apart", async () => {
    const v = accountsTopology();
    v.nodes = [...v.nodes, { id: "account:889900009999", kind: "account", name: "889900009999", account: "889900009999", label: "unknown" }];
    vi.mocked(api.awsTopology).mockResolvedValue(v);
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    expect(document.querySelector(`[data-account-card="${UNKNOWN}"]`)?.textContent).toContain("8899-0000-1234");
    expect(document.querySelector('[data-account-card="889900009999"]')?.textContent).toContain("8899-0000-9999");
  });
});

describe("AWS Topology first read", () => {
  it("shows an account in its first read with its capped counts and the reason", async () => {
    const v = accountsTopology();
    v.nodes = v.nodes.map((n) => (n.account === DATA ? { ...n, read: "partial", not_read_reason: "first_read_in_progress", resources_capped: true } : n));
    vi.mocked(api.awsTopology).mockResolvedValue({ ...v, regions: ["eu-west-1", "us-east-1"] });
    page("/aws/topology?level=accounts");
    await screen.findByText("Organization");
    const card = document.querySelector(`[data-account-card="${DATA}"]`) as HTMLElement;
    expect(card.textContent).toContain("900+ resources");
    expect(card.textContent).toContain("First read in progress");
    expect(screen.getByRole("button", { name: /^Regions: / }).textContent).toContain("2 regions");
  });
});

describe("AWS Topology opening scroll and zoom control", () => {
  /** The settled estate as the server answers it. */
  function settledAnswer() {
    const ids = ["network", "prod", "platform", "data", "sandbox"];
    const node = (n: string, i: number) => ({
      id: `account:12340000000${i}`,
      kind: "account" as const,
      name: n,
      account: `12340000000${i}`,
      label: "connected" as const,
      role: n === "network" ? ("hub" as const) : ("spoke" as const),
      read: n === "sandbox" ? ("not_read" as const) : ("read" as const),
      resources: n === "sandbox" ? undefined : 60 + i,
    });
    const id = (n: string) => `account:12340000000${ids.indexOf(n)}`;
    const others = Array.from({ length: 9 }, (_, i) => ({ id: `account:99990000000${i}`, kind: "account" as const, name: `99990000000${i}`, account: `99990000000${i}`, label: "unknown" as const }));
    const link = (from: string, to: string, type: string, seen: "both" | "one") => ({ from, to, type, kind: "configured" as const, count: 2, both_sides: seen === "both" ? 2 : 0, seen_from: seen });
    return {
      ...accountsTopology(),
      nodes: [...ids.map(node), { id: "account:111100001111", kind: "account" as const, name: "Management", account: "111100001111", label: "same_org" as const }, ...others],
      links: [
        ...["prod", "platform", "data"].map((s) => link(id(s), id("network"), "attached_to_transit", "both")),
        link(id("platform"), id("prod"), "alias_of", "both"),
        ...["network", "prod", "platform", "data"].flatMap((s, si) => [0, 1, 2, 3, 4].map((k) => link(id(s), others[(si * 2 + k) % 9].id, "trusts", "one"))),
      ],
    };
  }

  it.each(["dark", "light"])("opens the settled estate at 342 px (%s) with the Organization heading in view", async (theme) => {
    document.documentElement.dataset.theme = theme;
    const innerHeight = window.innerHeight;
    Object.defineProperty(window, "innerHeight", { configurable: true, value: 800 });
    try {
      await atWidth(342, async () => {
        const answer = settledAnswer();
        vi.mocked(api.awsTopology).mockResolvedValue(answer);
        page("/aws/topology?level=accounts&view=map");
        expect((await found('[data-heading="organization"]')).textContent).toBe("Organization");
        const plan = layoutAccounts(answer.nodes, answer.links);
        // Too big to read whole at phone width: it opens at the readable zoom from its top-left.
        // Accounts opens whole down to 0.55; too big even then at phone width, it opens at 0.55 from its top-left.
        const at = openingViewport(plan, { width: 342, height: canvasHeight(plan, 342, mapHeight(), ACCOUNTS_READABLE_ZOOM) }, { readable: ACCOUNTS_READABLE_ZOOM });
        expect(at.zoom).toBe(ACCOUNTS_READABLE_ZOOM);
        await waitFor(() => expect(viewport()).toEqual(at));
        // The frame's top-left corner, where its heading sits, is in view.
        const frame = plan.frames.find((f) => f.id === ORG_FRAME)!;
        const left = frame.x * at.zoom + at.x;
        const top = frame.y * at.zoom + at.y;
        expect(left).toBeGreaterThanOrEqual(0);
        expect(top).toBeGreaterThanOrEqual(0);
        expect(left + 140 * at.zoom).toBeLessThanOrEqual(342);
      });
    } finally {
      Object.defineProperty(window, "innerHeight", { configurable: true, value: innerHeight });
      delete document.documentElement.dataset.theme;
    }
  });

  it("puts the map's controls in a bar above the map, outside the pane, so none covers a card", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const zoom = screen.getByRole("group", { name: "Zoom" });
    const canvas = document.querySelector("[data-canvas]") as HTMLElement;
    const pane = canvas.querySelector("[data-map-pane]") as HTMLElement;
    expect(canvas.contains(zoom)).toBe(true);
    expect(pane.contains(zoom)).toBe(false);
    expect(zoom.closest("[data-map-toolbar]")).not.toBeNull();
    // The hops sit in the same bar.
    expect(within(canvas.querySelector("[data-map-toolbar]") as HTMLElement).getByRole("group", { name: "Hops" })).toBeTruthy();
    expect(within(zoom).getAllByRole("button").map((b) => b.getAttribute("aria-label"))).toEqual(["Zoom in", "Zoom out", "Fit all cards in view"]);
    expect(screen.getByRole("button", { name: "Overview map" })).toBeTruthy();
  });

  it("downloads the map as an SVG of the whole map", async () => {
    const created: Blob[] = [];
    const create = vi.fn((b: Blob) => {
      created.push(b);
      return "blob:map";
    });
    Object.defineProperty(URL, "createObjectURL", { configurable: true, value: create });
    Object.defineProperty(URL, "revokeObjectURL", { configurable: true, value: vi.fn() });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    try {
      vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
      page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
      await screen.findByText("checkout:42");
      const button = screen.getByRole("button", { name: "Download the map" });
      fireEvent.click(button);
      expect(button.getAttribute("aria-expanded")).toBe("true");
      const choices = screen.getByRole("group", { name: "Download as" });
      // Opening moves focus to the first choice; the arrows move between them.
      await waitFor(() => expect(document.activeElement?.textContent).toBe("PNG image"));
      fireEvent.keyDown(document.activeElement as Element, { key: "ArrowDown" });
      expect(document.activeElement?.textContent).toBe("SVG image");
      fireEvent.click(within(choices).getByRole("button", { name: "SVG image" }));
      await waitFor(() => expect(click).toHaveBeenCalled());
      expect(created[0].type).toContain("image/svg+xml");
      const svg = await new Promise<string>((resolve) => {
        const r = new FileReader();
        r.onload = () => resolve(String(r.result));
        r.readAsText(created[0]);
      });
      expect(svg).toContain("checkout:42");
      expect(svg.match(/<path /g)).toHaveLength(layoutFocus(focusTopology().nodes, focusTopology().links, TG).edges.length);
      expect(screen.queryByRole("group", { name: "Download as" })).toBeNull();
      expect(document.activeElement).toBe(button);
    } finally {
      click.mockRestore();
    }
  });

  it("says so when the PNG cannot be drawn, never failing silently", async () => {
    Object.defineProperty(URL, "createObjectURL", { configurable: true, value: vi.fn(() => "blob:map") });
    Object.defineProperty(URL, "revokeObjectURL", { configurable: true, value: vi.fn() });
    // An image that fails to load, as a browser does past its canvas limits.
    class BrokenImage {
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      set src(_: string) {
        queueMicrotask(() => this.onerror?.());
      }
    }
    vi.stubGlobal("Image", BrokenImage);
    try {
      vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
      page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
      await screen.findByText("checkout:42");
      fireEvent.click(screen.getByRole("button", { name: "Download the map" }));
      fireEvent.click(within(screen.getByRole("group", { name: "Download as" })).getByRole("button", { name: "PNG image" }));
      expect(await screen.findByText("Couldn't download the map")).toBeTruthy();
      expect(screen.getByText(/Download the SVG instead/)).toBeTruthy();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("brings a card reached by Tab into view when it is outside it, but never moves one pressed with the pointer", async () => {
    vi.mocked(api.awsTopology).mockResolvedValue(focusTopology());
    page(`/aws/topology?level=focus&account=${PROD}&ref=${encodeURIComponent(TG)}&sel=${encodeURIComponent(TG)}`);
    await screen.findByText("checkout:42");
    const plan = focusPlan(focusTopology(), 0);
    const size = { width: 960, height: canvasHeight(plan, 0, mapHeight(), READABLE_ZOOM) };
    await waitFor(() => expect(viewport()).toEqual(openingViewport(plan, size, { readable: READABLE_ZOOM })));
    // Zoomed in by hand, the left-most resource card is out of view.
    const zoomGroup = screen.getByRole("group", { name: "Zoom" });
    for (let i = 0; i < 10; i++) fireEvent.click(within(zoomGroup).getByRole("button", { name: "Zoom in" }));
    await waitFor(() => expect(viewport().zoom).toBeGreaterThan(1.5));
    const before = viewport();
    const outside = (b: { x: number; y: number; w: number; h: number }) => {
      const left = b.x * before.zoom + before.x;
      const top = b.y * before.zoom + before.y;
      return left < 0 || top < 0 || left + b.w * before.zoom > size.width || top + b.h * before.zoom > size.height;
    };
    const far = [...plan.boxes.values()].find((b) => b.id !== "far-lb" && outside(b))!;
    expect(far, "a resource card out of view").toBeDefined();
    const card = document.querySelector(`[data-node="${far.id}"]`) as HTMLButtonElement;
    expect(card.tagName).toBe("BUTTON");
    // Pressed with the pointer: focus lands but the map stays where it is, so the click lands on the card.
    // (The press is sent to the page: the map listens for it on the document, and jsdom's mouse events lack the view d3 reads.)
    fireEvent.pointerDown(document.body);
    fireEvent.mouseDown(document.body);
    card.focus();
    await act(async () => {});
    expect(viewport()).toEqual(before);
    card.blur();
    // Reached from the keyboard: the map brings it into view.
    fireEvent.keyDown(document.body, { key: "Tab" });
    card.focus();
    await waitFor(() => {
      const v = viewport();
      expect(v.zoom).toBe(before.zoom);
      expect(Math.abs((far.x + far.w / 2) * v.zoom + v.x - size.width / 2)).toBeLessThanOrEqual(1);
    });
  });
});
