// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useNavigate } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { LocationProbe } from "../shared/LocationProbe";
import { api, ApiError } from "@/lib/api";
import { resourcesRetry, type FacetValue, type ResourceItem, type ResourceListView } from "@/lib/awsResources";
import { AwsResourcesPage } from "./AwsResourcesPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { coverageView, DATA, NETWORK, PLATFORM, PROD } from "../shared/estateFixtures";
import { openPageWarnings } from "@/test-utils/pageWarnings";
import { awsAccount, awsSettings } from "../awsFixtures";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsResources: vi.fn(), awsSettings: vi.fn(), awsCoverage: vi.fn() } };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title, subtitle, titleAside }: { title: string; subtitle?: string; titleAside?: React.ReactNode }) => (
    <>
      <h1>
        {title} {subtitle}
      </h1>
      {titleAside}
    </>
  ),
}));

const fv = (value: string, count: number | null, label = value): FacetValue => ({ value, label, count });

function item(over: Partial<ResourceItem> = {}): ResourceItem {
  return {
    arn: "arn:aws:ecs:eu-west-1:333344445555:service/prod/payments-api",
    id: "service/prod/payments-api",
    name: "payments-api",
    type: "ecs:service",
    type_label: "ECS service",
    account: PROD,
    account_name: "prod",
    region: "eu-west-1",
    vpc: "vpc-0a4d1e7c",
    issues: { top: "critical", count: 2, by_severity: { critical: 2 }, capped: false },
    ...over,
  };
}

function listView(over: Partial<ResourceListView> = {}): ResourceListView {
  return {
    enabled: true,
    items: [
      item(),
      item({ arn: "arn:aws:ec2:eu-west-1:333344445555:instance/i-0f3c9a1b7e2d45c68", id: "i-0f3c9a1b7e2d45c68", name: "", type: "ec2:instance", type_label: "EC2 instance", issues: { top: "high", count: 1, by_severity: { high: 1 }, capped: true } }),
      item({ arn: "arn:aws:iam::333344445555:role/payments-task", id: "role/payments-task", name: "payments-task", type: "iam:role", type_label: "IAM role", region: "global", issues: { count: 0, by_severity: {}, capped: false } }),
    ],
    total: 38,
    total_capped: false,
    total_all: 353,
    total_all_capped: false,
    next_cursor: null,
    facets: {
      account: [fv(PROD, 19, "prod"), fv(PLATFORM, 7, "platform"), fv(NETWORK, 4, "network"), fv(DATA, 3, "data"), fv("444455556666", 3, "shared-services"), fv("999900001111", null, "audit")],
      region: [fv("eu-west-1", 22), fv("eu-central-1", 8), fv("global", 5)],
      type: Array.from({ length: 13 }, (_, i) => fv(`t${i}`, 20 - i, `Type ${i}`)),
      vpc: [fv("vpc-0a4d1e7c", 17), fv("none", 12, "No VPC")],
      tag_keys: [
        { key: "team", count: 38 },
        { key: "env", count: 38 },
        { key: "owner", count: 36 },
        { key: "cost-center", count: 35 },
        { key: "app", count: 31 },
        { key: "cost-allocation", count: 9 },
      ],
      tag_values: {},
      tag_keys_matching: 27,
      tag_keys_total: 27,
      more: { type: 4, tag_keys: 21 },
    },
    coverage: { accounts: [{ account: PROD, name: "prod", read: "read" }], regions: [{ region: "eu-west-1", read: "read" }] },
    ...over,
  };
}

/** The params of the last list request. */
function lastQuery(): URLSearchParams {
  const calls = vi.mocked(api.awsResources).mock.calls.map((c) => c[0]);
  return new URLSearchParams(calls[calls.length - 1]);
}

function location(): URLSearchParams {
  return new URLSearchParams((screen.getByTestId("location").textContent ?? "").split("?")[1] ?? "");
}

function facet(group: string): HTMLElement {
  const el = document.querySelector(`[data-facet="${group}"]`);
  if (!el) throw new Error(`no facet ${group}`);
  return el as HTMLElement;
}

beforeEach(() => {
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.awsResources).mockResolvedValue(listView());
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = (path = "/aws/resources") => renderAwsPage(<AwsResourcesPage />, path, "/aws/resources");

describe("AWS Resources: URL state", () => {
  it("reads its filters, sort and search from the URL and sends them", async () => {
    page(`/aws/resources?account=${PROD}&tag_value=team%09payments&type=t1&sort=name&dir=asc&q=pay`);
    await screen.findByText("payments-api");
    const q = lastQuery();
    expect(q.getAll("account")).toEqual([PROD]);
    expect(q.getAll("tag_value")).toEqual(["team\tpayments"]);
    expect(q.getAll("type")).toEqual(["t1"]);
    expect(q.get("sort")).toBe("name");
    expect(q.get("dir")).toBe("asc");
    expect(q.get("q")).toBe("pay");
    expect(q.get("limit")).toBe("50");
    // The key the URL filters on starts open, so its values are asked for.
    expect(q.getAll("tag_key_values")).toEqual(["team"]);
    expect((screen.getByLabelText("Search name or ID") as HTMLInputElement).value).toBe("pay");
  });

  it("writes a ticked value to the URL and shows it as a removable chip", async () => {
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("account")).getByRole("checkbox", { name: /platform/ }));
    await waitFor(() => expect(location().getAll("account")).toEqual([PLATFORM]));
    await waitFor(() => expect(lastQuery().getAll("account")).toEqual([PLATFORM]));
    const chips = screen.getByRole("list", { name: "Active filters" });
    expect(within(chips).getByText("platform")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Remove filter platform" }));
    await waitFor(() => expect(location().getAll("account")).toEqual([]));
  });

  it("shares one account state between the top bar and the card", async () => {
    page(`/aws/resources?account=${PROD}&account=${PLATFORM}`);
    await screen.findByText("payments-api");
    expect(screen.getByRole("button", { name: /^Accounts: / }).textContent).toContain("2 accounts");
    expect((within(facet("account")).getByRole("checkbox", { name: /prod/ }) as HTMLInputElement).checked).toBe(true);
  });

  it("writes the search to the URL once typing pauses, from two characters", async () => {
    page();
    await screen.findByText("payments-api");
    const box = screen.getByLabelText("Search name or ID");
    fireEvent.change(box, { target: { value: "p" } });
    fireEvent.change(box, { target: { value: "pay" } });
    await waitFor(() => expect(location().get("q")).toBe("pay"));
    await waitFor(() => expect(lastQuery().get("q")).toBe("pay"));
  });
});

describe("AWS Resources: filter card", () => {
  it("shows five values per group, then + N more counting the values the server left out", async () => {
    page();
    await screen.findByText("payments-api");
    const types = facet("type");
    expect(within(types).getAllByRole("checkbox")).toHaveLength(5);
    // 13 listed, 5 shown, 4 more the server did not list.
    const more = within(types).getByRole("button", { name: "+ 12 more types" });
    fireEvent.click(more);
    expect(within(types).getAllByRole("checkbox")).toHaveLength(13);
    expect(within(types).getByRole("button", { name: "Show less" })).toBeTruthy();
    expect(within(facet("account")).getByRole("button", { name: "+ 1 more account" })).toBeTruthy();
  });

  it("reads an account not read yet as not read yet, never 0", async () => {
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("account")).getByRole("button", { name: "+ 1 more account" }));
    const audit = facet("account").querySelector('[data-facet-value="999900001111"]') as HTMLElement;
    expect(audit.textContent).toContain("not read yet");
    expect(audit.textContent).not.toMatch(/\b0\b/);
  });

  it("opens a tag key: asks for its values, ticks one into the URL, + N more values", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const p = new URLSearchParams(q);
      if (!p.getAll("tag_key_values").includes("team")) return listView();
      const values = ["payments", "checkout", "platform", "data", "identity", "search", "ads"].map((v, i) => fv(v, 38 - i * 4));
      return listView({ facets: { ...listView().facets, tag_values: { team: values }, more: { ...listView().facets.more, "tag:team": 2 } } });
    });
    page();
    await screen.findByText("payments-api");
    const tags = facet("tags");
    expect(within(tags).getAllByRole("button", { expanded: false })).toHaveLength(5);
    expect(within(tags).getByRole("button", { name: "+ 22 more keys" })).toBeTruthy();
    fireEvent.click(within(tags).getByRole("button", { name: /team/ }));
    await waitFor(() => expect(lastQuery().getAll("tag_key_values")).toEqual(["team"]));
    const values = await waitFor(() => {
      const el = tags.querySelector('[data-tag-values="team"]');
      if (!el) throw new Error("no values yet");
      return el as HTMLElement;
    });
    expect(within(values).getAllByRole("checkbox")).toHaveLength(5);
    expect(within(values).getByRole("button", { name: "+ 4 more values" })).toBeTruthy();
    fireEvent.click(within(values).getByRole("checkbox", { name: /payments/ }));
    await waitFor(() => expect(location().getAll("tag_value")).toEqual(["team\tpayments"]));
  });

  it("searches tag keys on the server and says how many match", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const p = new URLSearchParams(q);
      if (p.get("tag_key_q") !== "cost") return listView();
      return listView({
        facets: {
          ...listView().facets,
          tag_keys: [{ key: "cost-center", count: 212 }, { key: "cost-allocation", count: 41 }, { key: "finops-cost-owner", count: 9 }],
          tag_keys_matching: 3,
          tag_keys_total: 42,
          more: {},
        },
      });
    });
    page();
    await screen.findByText("payments-api");
    fireEvent.change(screen.getByLabelText("Search tags"), { target: { value: "cost" } });
    await waitFor(() => expect(lastQuery().get("tag_key_q")).toBe("cost"));
    const tags = facet("tags");
    await waitFor(() =>
      expect(Array.from(tags.querySelectorAll("[data-tag-key]")).map((e) => e.getAttribute("data-tag-key"))).toEqual(["cost-center", "cost-allocation", "finops-cost-owner"]),
    );
    expect(tags.querySelector("[data-tag-matches]")?.textContent).toBe("3 of 42 keys match");
    expect(within(tags).queryByRole("button", { name: /more keys/ })).toBeNull();
  });

  it("counts the keys past the ones listed from the server's match count", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ facets: { ...listView().facets, tag_keys_matching: 250, tag_keys_total: 250, more: { tag_keys: 1 } } }));
    page();
    await screen.findByText("payments-api");
    expect(within(facet("tags")).getByRole("button", { name: "+ 245 more keys" })).toBeTruthy();
  });
});

describe("AWS Resources: rows", () => {
  it("shows No name, and cuts a long ID in the middle with the full value for tooltip, reader and copy", async () => {
    const arn = "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill-worker";
    vi.mocked(api.awsResources).mockResolvedValue(listView({ items: [item({ arn, id: arn, name: "" })] }));
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    page();
    const row = (await screen.findByText("No name")).closest("tr") as HTMLElement;
    const id = row.querySelector("[data-id]") as HTMLElement;
    const shown = id.querySelector('[aria-hidden="true"]')?.textContent ?? "";
    expect(shown).toContain("…");
    expect(shown.startsWith("arn:aws:lamb")).toBe(true);
    expect(shown.endsWith("fill-worker")).toBe(true);
    expect(id.getAttribute("title")).toBe(arn);
    expect(id.querySelector(".sr-only")?.textContent).toBe(arn);
    fireEvent.click(within(row).getByRole("button", { name: `Copy ARN ${arn}` }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(arn));
  });

  it("fits every column, Issues included, in the table's narrowest width", async () => {
    page();
    await screen.findByText("payments-api");
    const table = document.querySelector("[data-resource-table] table") as HTMLElement;
    const rem = (v: string) => Number(v) * 16;
    const min = rem(/min-w-\[(\d+(?:\.\d+)?)rem\]/.exec(table.className)?.[1] ?? "NaN");
    let percent = 0;
    let fixed = 0;
    for (const col of table.querySelectorAll("col")) {
      const w = /w-\[(\d+(?:\.\d+)?)(%|rem)\]/.exec(col.className);
      if (!w) throw new Error(`col without a width: ${col.className}`);
      if (w[2] === "%") percent += Number(w[1]);
      else fixed += rem(w[1]);
    }
    // The card beside the filters at 1280 wide with the sidebar open is about 718 px.
    expect(min).toBeLessThanOrEqual(718);
    expect((percent / 100) * min + fixed).toBeLessThanOrEqual(min);
    // Cut cells keep their full value in the tooltip.
    const first = table.querySelector("tbody tr") as HTMLElement;
    const cells = first.querySelectorAll("td");
    expect(cells[2].getAttribute("title")).toBe("ECS service");
    expect(cells[0].getAttribute("title")).toBe("payments-api");
  });

  it("gives the Region a fixed width that holds the longest Region code whole", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({ items: [item({ arn: "arn:aws:ec2:ap-southeast-5:111122223333:instance/i-1", name: "edge-a", region: "ap-southeast-5" })] }),
    );
    page();
    const row = (await screen.findByText("edge-a")).closest("tr") as HTMLElement;
    const table = row.closest("table") as HTMLElement;
    const heads = Array.from(table.querySelectorAll("thead th")).map((th) => th.textContent?.trim().toLowerCase() ?? "");
    const at = heads.findIndex((h) => h.startsWith("region"));
    const cell = row.querySelectorAll("td")[at];
    expect(cell.textContent).toBe("ap-southeast-5");
    // A width in rem, not a share of the table: at least 14 characters of 14 px text and the cell's padding.
    const w = /w-\[(\d+(?:\.\d+)?)rem\]/.exec(table.querySelectorAll("col")[at].className);
    expect(w, "Region column width in rem").not.toBeNull();
    expect(Number(w![1])).toBeGreaterThanOrEqual(7.5);
  });

  it("draws one issues chip: the top severity and its count, + when capped, a dash when none", async () => {
    page();
    await screen.findByText("payments-api");
    const rows = Array.from(document.querySelectorAll("tbody tr")) as HTMLElement[];
    expect(rows[0].querySelector("[data-issues-chip]")?.textContent).toBe("2 Critical");
    expect(rows[1].querySelector("[data-issues-chip]")?.textContent).toBe("1+ High");
    expect(rows[2].querySelector("[data-issues-chip]")).toBeNull();
    expect(rows[2].querySelector('[data-empty-value] [aria-hidden]')?.textContent).toBe("—");
  });

  it("opens the severity breakdown on click as a disclosure outside the table, and Escape returns focus", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({ items: [item({ issues: { top: "critical", count: 13, by_severity: { critical: 4, high: 3, medium: 5, low: 1 }, capped: false } })] }),
    );
    page();
    await screen.findByText("payments-api");
    const chip = document.querySelector("[data-issues-chip]") as HTMLElement;
    expect(chip.textContent).toBe("4 Critical");
    expect(chip.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(chip);
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    const panel = document.querySelector("[data-issues-popover]") as HTMLElement;
    expect(chip.getAttribute("aria-controls")).toBe(panel.id);
    // It holds a link, so it is no tooltip; it lives outside the table's scroll box.
    expect(screen.queryByRole("tooltip")).toBeNull();
    expect(panel.closest("[data-resource-table]")).toBeNull();
    expect(panel.textContent).toContain("13 open issues");
    expect(Array.from(panel.querySelectorAll("[data-severity-count]")).map((e) => e.textContent)).toEqual(["Critical4", "High3", "Medium5", "Low1"]);
    // Moving the pointer from the chip onto the panel keeps it open.
    fireEvent.mouseLeave(chip, { relatedTarget: panel });
    expect(document.querySelector("[data-issues-popover]")).not.toBeNull();
    fireEvent.keyDown(panel, { key: "Escape" });
    expect(document.querySelector("[data-issues-popover]")).toBeNull();
    expect(document.activeElement).toBe(chip);
    // A second click (a tap) toggles it.
    fireEvent.click(chip);
    fireEvent.click(chip);
    expect(document.querySelector("[data-issues-popover]")).toBeNull();
  });

  it("reads capped issues with no count as not counted, never as none", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ items: [item({ issues: { count: 0, by_severity: {}, capped: true } })] }));
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-issues-none]")).toBeNull();
    const unknown = document.querySelector("[data-issues-unknown]") as HTMLElement;
    expect(unknown.hasAttribute("aria-label")).toBe(false);
    expect(unknown.querySelector(".sr-only")?.textContent).toBe(": this account has more open issues than one read takes");
    expect(unknown.textContent?.startsWith("Not counted")).toBe(true);
    expect(unknown.textContent).not.toContain("0+");
  });

  it("tells issues not read apart from no open issues", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({ items: [item({ issues: null }), item({ arn: "arn:aws:iam::333344445555:role/quiet", name: "quiet", issues: { count: 0, by_severity: {}, capped: false } })] }),
    );
    page();
    await screen.findByText("payments-api");
    const notRead = document.querySelector('[data-issues-none="not_read"]') as HTMLElement;
    expect(notRead.textContent).toBe("Not read");
    expect(notRead.hasAttribute("aria-label")).toBe(false);
    const none = screen.getByText("quiet").closest("tr")?.querySelector("[data-empty-value]") as HTMLElement;
    expect(none.querySelector('[aria-hidden]')?.textContent).toBe("—");
    expect(none.querySelector(".sr-only")?.textContent).toBe("No open issues");
    expect(none.hasAttribute("aria-label")).toBe(false);
  });

  it("names the accounts with partial issue counts once, under the count", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        items: [
          item({ issues: { top: "high", count: 3, by_severity: { high: 3 }, capped: true } }),
          item({ arn: "arn:aws:s3:::logs", name: "logs", issues: { count: 0, by_severity: {}, capped: true } }),
          item({ arn: "arn:aws:s3:::data-lake", name: "data-lake", account: DATA, account_name: "data", issues: { count: 0, by_severity: {}, capped: true } }),
          item({ arn: "arn:aws:s3:::net", name: "net", account: NETWORK, account_name: "network", issues: { count: 1, by_severity: { low: 1 }, top: "low", capped: false } }),
        ],
      }),
    );
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count-line] [data-issues-partial]")).toBeNull();
    const lines = (openPageWarnings() as HTMLElement).querySelectorAll("[data-issues-partial]");
    expect(lines).toHaveLength(1);
    expect(lines[0].textContent).toBe("Partial issue counts: prod and data");
  });

  it("has no partial issue line when every count is whole", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ items: [item()] }));
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-issues-partial]")).toBeNull();
    expect(document.querySelector("[data-page-warnings]")).toBeNull();
  });
});

describe("AWS Resources: paging and sort", () => {
  it("pages by cursor and comes back with Previous", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const p = new URLSearchParams(q);
      return p.get("cursor") === "c2" ? listView({ total: 120, next_cursor: "c3" }) : listView({ total: 120, next_cursor: "c2" });
    });
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-range]")?.textContent).toBe("1–3 of 120");
    expect(document.querySelector("[data-pages]")?.textContent).toBe("Page 1 of 3");
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await waitFor(() => expect(location().get("cursor")).toBe("c2"));
    expect(location().get("page")).toBe("2");
    await waitFor(() => expect(lastQuery().get("cursor")).toBe("c2"));
    await waitFor(() => expect(document.querySelector("[data-range]")?.textContent).toBe("51–53 of 120"));
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(location().has("cursor")).toBe(false));
    expect(location().has("page")).toBe(false);
  });

  it("starts again from page one on a filter change", async () => {
    page("/aws/resources?cursor=c2&page=2");
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("region")).getByRole("checkbox", { name: /eu-central-1/ }));
    await waitFor(() => expect(location().getAll("region")).toEqual(["eu-central-1"]));
    expect(location().has("cursor")).toBe(false);
    expect(location().has("page")).toBe(false);
    await waitFor(() => expect(lastQuery().has("cursor")).toBe(false));
  });

  it("sorts on the server and starts again from page one on a sort change", async () => {
    page("/aws/resources?cursor=c2&page=2");
    await screen.findByText("payments-api");
    expect(screen.getByRole("columnheader", { name: /Issues/ }).getAttribute("aria-sort")).toBe("descending");
    fireEvent.click(screen.getByRole("button", { name: /^Name/ }));
    await waitFor(() => expect(location().get("sort")).toBe("name"));
    expect(location().get("dir")).toBe("asc");
    expect(location().has("cursor")).toBe(false);
    await waitFor(() => expect(lastQuery().get("sort")).toBe("name"));
    expect(lastQuery().has("cursor")).toBe(false);
  });

  it("drops a refused cursor and reads the first page", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      if (new URLSearchParams(q).get("cursor") === "stale") throw new ApiError(400, "invalid", { code: "invalid_query" });
      return listView();
    });
    page("/aws/resources?sort=name&dir=asc&cursor=stale&page=3");
    await screen.findByText("payments-api");
    expect(location().has("cursor")).toBe(false);
    expect(location().get("sort")).toBe("name");
  });
});

describe("AWS Resources: count line and export", () => {
  it("reads N of all resources from one request, with the filters as chips", async () => {
    page("/aws/resources?tag_value=team%09payments");
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("38 of 353 resources");
    expect(within(screen.getByRole("list", { name: "Active filters" })).getByText("team=payments")).toBeTruthy();
    // The "of 353" comes with the list: no second count request.
    expect(api.awsResources).toHaveBeenCalledTimes(1);
  });

  it("marks a partial total_all with + and says why once", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        total_all: 353,
        total_all_capped: true,
        coverage: { accounts: [{ account: DATA, name: "data", read: "partial" }], regions: [] },
      }),
    );
    page("/aws/resources?tag_value=team%09payments");
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("38 of 353+ resources");
    const partial = (openPageWarnings() as HTMLElement).querySelectorAll("[data-partial]");
    expect(partial).toHaveLength(1);
    expect(partial[0].textContent).toContain("data not read in full");
  });

  it("reads the bare total with no filter", async () => {
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("38 resources");
  });

  it("says once why a partial count is partial, and marks the count N+", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        total: 291,
        total_capped: true,
        coverage: {
          accounts: [{ account: PROD, name: "prod", read: "read" }, { account: DATA, name: "data", read: "partial", reason: "first read running" }],
          regions: [{ region: "eu-south-2", read: "not_read" }],
        },
      }),
    );
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("291+ resources");
    expect(document.querySelector("[data-count-line] [data-partial]")).toBeNull();
    const partial = (openPageWarnings() as HTMLElement).querySelectorAll("[data-partial]");
    expect(partial).toHaveLength(1);
    expect(partial[0].textContent).toContain("data and eu-south-2 not read in full");
  });

  it("exports the current filters as CSV", async () => {
    page(`/aws/resources?account=${PROD}&tag_value=team%09payments&q=pay&cursor=c2&page=2`);
    await screen.findByText("payments-api");
    const href = screen.getByRole("link", { name: "Export CSV" }).getAttribute("href") ?? "";
    const p = new URLSearchParams(href.split("?")[1]);
    expect(href.startsWith("/api/admin/aws/resources?")).toBe(true);
    expect(p.get("format")).toBe("csv");
    expect(p.getAll("account")).toEqual([PROD]);
    expect(p.getAll("tag_value")).toEqual(["team\tpayments"]);
    expect(p.has("tag")).toBe(false);
    expect(p.get("q")).toBe("pay");
    expect(p.has("cursor")).toBe(false);
  });

  it("formats a large estate's counts", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ total: 48210, next_cursor: "c2" }));
    page();
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("48,210 resources");
    expect(document.querySelector("[data-range]")?.textContent).toBe("1–3 of 48,210");
    expect(document.querySelector("[data-pages]")?.textContent).toBe("Page 1 of 965");
  });
});

describe("AWS Resources: states", () => {
  it("names the connector off", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ enabled: false }));
    page();
    expect(await screen.findByText(/The AWS connector is off/)).toBeTruthy();
    expect(api.awsResources).not.toHaveBeenCalled();
  });

  it("offers to connect an account when none is connected", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ summary: { ...coverageView().summary, accounts_total: 0, accounts_read: 0 } }));
    page();
    expect(await screen.findByText(/No AWS account is connected/)).toBeTruthy();
  });

  it("shows a skeleton while loading", () => {
    vi.mocked(api.awsResources).mockReturnValue(new Promise(() => {}));
    page();
    expect(document.querySelector("[data-loading]")).not.toBeNull();
  });

  it("says when the filters match nothing and clears them", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) =>
      new URLSearchParams(q).has("tag_value") ? listView({ items: [], total: 0 }) : listView(),
    );
    page("/aws/resources?tag_value=env%09dev&tag_value=owner%09legacy");
    expect(await screen.findByText("No resources match these filters")).toBeTruthy();
    await waitFor(() => expect(document.querySelector("[data-count]")?.textContent).toBe("0 of 353 resources"));
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(location().getAll("tag_value")).toEqual([]));
    expect(await screen.findByText("payments-api")).toBeTruthy();
  });

  it("names refused filters plainly and clears them", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      if (new URLSearchParams(q).has("tag_value")) throw new ApiError(400, "invalid", { code: "invalid_query" });
      return listView();
    });
    page("/aws/resources?tag_value=secret%09x");
    expect(await screen.findByText(/These filters don't work together/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(location().getAll("tag_value")).toEqual([]));
    expect(await screen.findByText("payments-api")).toBeTruthy();
  });

  it("uses no dot separator anywhere on the page", async () => {
    page("/aws/resources?tag_value=team%09payments");
    await screen.findByText("payments-api");
    fireEvent.click(document.querySelector("[data-issues-chip]") as HTMLElement);
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
  });
});

describe("AWS Resources: review fixes", () => {
  it("keeps what is typed in the search box when it shortens below two characters or ends in a space", async () => {
    page();
    await screen.findByText("payments-api");
    const box = screen.getByLabelText("Search name or ID") as HTMLInputElement;
    fireEvent.change(box, { target: { value: "pay" } });
    await waitFor(() => expect(location().get("q")).toBe("pay"));
    fireEvent.change(box, { target: { value: "p" } });
    await waitFor(() => expect(location().has("q")).toBe(false));
    expect(box.value).toBe("p");
    fireEvent.change(box, { target: { value: "pay " } });
    await waitFor(() => expect(location().get("q")).toBe("pay"));
    expect(box.value).toBe("pay ");
  });

  it("asks for the values of at most 20 tag keys, closing the oldest", async () => {
    const keys = Array.from({ length: 25 }, (_, i) => ({ key: `k${String(i).padStart(2, "0")}`, count: 100 - i }));
    vi.mocked(api.awsResources).mockResolvedValue(listView({ facets: { ...listView().facets, tag_keys: keys, tag_keys_matching: 25, tag_keys_total: 25, more: {} } }));
    page();
    await screen.findByText("payments-api");
    const tags = facet("tags");
    fireEvent.click(within(tags).getByRole("button", { name: "+ 20 more keys" }));
    for (let i = 0; i < 21; i++) fireEvent.click(within(tags).getByRole("button", { name: new RegExp(`^k${String(i).padStart(2, "0")}`) }));
    await waitFor(() => expect(lastQuery().getAll("tag_key_values")).toHaveLength(20));
    expect(lastQuery().getAll("tag_key_values")).not.toContain("k00");
    expect(lastQuery().getAll("tag_key_values")).toContain("k20");
  });

  it("recovers from a refused tag key request with Clear filters", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      if (new URLSearchParams(q).getAll("tag_key_values").includes("env")) throw new ApiError(400, "invalid", { code: "invalid_query" });
      return listView();
    });
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("tags")).getByRole("button", { name: /^env/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Clear filters" }));
    expect(await screen.findByText("payments-api")).toBeTruthy();
    expect(lastQuery().has("tag_key_values")).toBe(false);
  });

  it("asks once on a refused query, with no retry", async () => {
    vi.mocked(api.awsResources).mockRejectedValue(new ApiError(400, "invalid", { code: "invalid_query" }));
    renderAwsPage(<AwsResourcesPage />, "/aws/resources?tag_value=x%09y", "/aws/resources");
    expect(await screen.findByText(/These filters don't work together/)).toBeTruthy();
    expect(resourcesRetry(() => true)(0, new ApiError(400, "invalid"))).toBe(false);
    expect(resourcesRetry(() => true)(0, new ApiError(500, "boom"))).toBe(true);
  });

  it("leaves accounts and Regions out of the of-N figure", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ total: 120, total_all: 120 }));
    page(`/aws/resources?account=${PROD}&region=eu-west-1`);
    await screen.findByText("payments-api");
    expect(document.querySelector("[data-count]")?.textContent).toBe("120 resources");
  });

  it("offers the first page when a later page comes back empty, keeping the count", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) =>
      new URLSearchParams(q).get("cursor") === "c9" ? listView({ items: [], total: 120 }) : listView(),
    );
    page("/aws/resources?cursor=c9&page=5");
    const back = await screen.findByRole("button", { name: "Back to first page" });
    expect(document.querySelector("[data-count]")?.textContent).toBe("120 resources");
    expect(screen.queryByText("No resources")).toBeNull();
    // Past the end the pager names no page count, so it never reads "Page 5 of 3".
    expect(document.querySelector("[data-range]")?.textContent).toBe("0 of 120");
    expect(document.querySelector("[data-pages]")).toBeNull();
    fireEvent.click(back);
    await waitFor(() => expect(location().has("cursor")).toBe(false));
    expect(await screen.findByText("payments-api")).toBeTruthy();
  });

  it("shows a ticked value past the shown five with the API's label and count, the group's more counting the rest", async () => {
    const types = Array.from({ length: 8 }, (_, i) => fv(`t${i}`, 20 - i, `Type ${i}`));
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        facets: {
          ...listView().facets,
          // The ticked type has no row under the other filters: listed with its label, count 0, selected.
          type: [...types, { value: "role", label: "IAM role", count: 0, selected: true }],
          vpc: [fv("vpc-0a4d1e7c", 17), { value: "none", label: "No VPC", count: null, selected: true }],
          more: { type: 3 },
        },
      }),
    );
    page("/aws/resources?type=role&vpc=none");
    await screen.findByText("payments-api");
    const role = facet("type").querySelector('[data-facet-value="role"]') as HTMLElement;
    expect(role.textContent).toContain("IAM role");
    expect(role.textContent).toContain("0");
    expect((within(role).getByRole("checkbox") as HTMLInputElement).checked).toBe(true);
    // 9 listed, 5 shown plus the ticked one, 3 more the server did not list.
    expect(within(facet("type")).getByRole("button", { name: "+ 6 more types" })).toBeTruthy();
    const vpc = facet("vpc").querySelector('[data-facet-value="none"]') as HTMLElement;
    expect(vpc.textContent).toContain("No VPC");
    expect(vpc.textContent).toContain("not read yet");
    const chips = screen.getByRole("list", { name: "Active filters" });
    expect(within(chips).getByText("IAM role")).toBeTruthy();
    expect(within(chips).getByText("No VPC")).toBeTruthy();
  });
  it("names one account the URL picked even when the account list does not know it, and counts several in words", async () => {
    page("/aws/resources?account=999900009999");
    await screen.findByText("payments-api");
    expect(screen.getByRole("button", { name: /^Accounts: / }).textContent).toContain("999900009999");
    cleanup();
    page("/aws/resources?region=eu-west-1&region=us-east-1");
    await screen.findByText("payments-api");
    expect(screen.getByRole("button", { name: /^Regions: / }).textContent).toContain("2 regions");
  });

  it("counts Regions as the other AWS pages do: global is a choice, not a Region", async () => {
    // The facets hold eu-west-1, eu-central-1 and global.
    Element.prototype.scrollIntoView = vi.fn();
    page();
    await screen.findByText("payments-api");
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("2 regions");
    fireEvent.click(picker);
    const options = screen.getAllByRole("option").map((o) => o.textContent);
    expect(options).toEqual(["2 regions", "eu-central-1 Frankfurt", "eu-west-1 Ireland", "Global"]);
    expect(options.join(" ")).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("lists only the Regions that hold resources in the selector, not every Region Settings reads", async () => {
    vi.mocked(api.awsSettings).mockResolvedValue(
      awsSettings({ accounts: [awsAccount({ regions: { selected: ["us-east-1", "us-west-2", "eu-west-1", "ap-southeast-1", "sa-east-1"], enabled: 5, not_enabled: [] } })] }),
    );
    vi.mocked(api.awsResources).mockResolvedValue(listView({ regions: ["eu-west-1", "us-east-1", "global"] }));
    Element.prototype.scrollIntoView = vi.fn();
    page();
    await screen.findByText("payments-api");
    await waitFor(() => expect(vi.mocked(api.awsSettings)).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("2 regions");
    fireEvent.click(picker);
    const options = screen.getAllByRole("option").map((o) => o.textContent ?? "");
    expect(options).toEqual(["2 regions", "eu-west-1 Ireland", "us-east-1 N. Virginia", "Global"]);
    expect(options.join(" ")).not.toMatch(/[·•∙]| — |complete|partly unknown/);
    for (const o of options) expect(o).not.toMatch(/[·•∙]| \. /);
  });

  it("labels the Region picker All, not 0 regions, before the first answer", async () => {
    vi.mocked(api.awsResources).mockReturnValue(new Promise(() => {}));
    page();
    await waitFor(() => expect(api.awsResources).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("labels the Region picker All, not 0 regions, when the list fails to load", async () => {
    vi.mocked(api.awsResources).mockRejectedValue(new ApiError(500, "boom"));
    page();
    await waitFor(() => expect(api.awsResources).toHaveBeenCalled());
    await waitFor(() => expect(document.querySelector("[data-loading]")).toBeNull());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("keeps a Region the URL picked in the selector when no resource is there, so it can be cleared", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ regions: ["eu-west-1"] }));
    Element.prototype.scrollIntoView = vi.fn();
    page("/aws/resources?region=sa-east-1");
    await screen.findByText("payments-api");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const options = screen.getAllByRole("option").map((o) => o.textContent);
    expect(options).toEqual(["2 regions", "eu-west-1 Ireland", "sa-east-1 São Paulo"]);
    expect(options.join(" ")).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("hides a Region with no resources in the filter card unless ticked, and keeps one not read yet", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        facets: {
          ...listView().facets,
          region: [fv("eu-west-1", 22), fv("us-west-2", 0), { value: "sa-east-1", label: "sa-east-1", count: 0, selected: true }, fv("eu-south-2", null)],
        },
      }),
    );
    page("/aws/resources?region=sa-east-1");
    await screen.findByText("payments-api");
    const region = facet("region");
    expect(region.querySelector('[data-facet-value="us-west-2"]')).toBeNull();
    expect(region.querySelector('[data-facet-value="sa-east-1"]')).not.toBeNull();
    expect(region.querySelector('[data-facet-value="eu-south-2"]')?.textContent).toContain("not read yet");
    expect(region.querySelector('[data-facet-value="eu-west-1"]')).not.toBeNull();
    expect(within(region).queryByRole("button", { name: /more/ })).toBeNull();
  });

  it("pages forward twice and back once to page two", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const c = new URLSearchParams(q).get("cursor");
      return listView({ total: 120, next_cursor: c === "c2" ? "c3" : c === "c3" ? null : "c2" });
    });
    page();
    await screen.findByText("payments-api");
    const nextButton = () => screen.getByRole("button", { name: "Next" }) as HTMLButtonElement;
    fireEvent.click(nextButton());
    await waitFor(() => expect(lastQuery().get("cursor")).toBe("c2"));
    await waitFor(() => expect(nextButton().getAttribute("aria-disabled")).toBeNull());
    expect(document.querySelector("[data-range]")?.textContent).toBe("51–53 of 120");
    fireEvent.click(nextButton());
    await waitFor(() => expect(document.querySelector("[data-range]")?.textContent).toBe("101–103 of 120"));
    await waitFor(() => expect(lastQuery().get("cursor")).toBe("c3"));
    expect(location().get("cursor")).toBe("c3");
    await waitFor(() => expect(nextButton().getAttribute("aria-disabled")).toBe("true"));
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(location().get("cursor")).toBe("c2"));
    expect(location().get("page")).toBe("2");
    await waitFor(() => expect(document.querySelector("[data-range]")?.textContent).toBe("51–53 of 120"));
  });
});

describe("AWS Resources: tag filters on the wire", () => {
  function teamValues(values: FacetValue[], key = "team") {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const p = new URLSearchParams(q);
      if (!p.getAll("tag_key_values").includes(key)) return listView({ facets: { ...listView().facets, tag_keys: [{ key, count: 38 }], tag_keys_matching: 1, tag_keys_total: 1 } });
      return listView({ facets: { ...listView().facets, tag_keys: [{ key, count: 38 }], tag_keys_matching: 1, tag_keys_total: 1, tag_values: { [key]: values } } });
    });
  }

  it("loads an old tag= link and writes it back in the new form", async () => {
    page("/aws/resources?tag=team%3Dpay%3Dments&tag=env");
    await screen.findByText("payments-api");
    await waitFor(() => expect(location().has("tag")).toBe(false));
    expect(location().getAll("tag_key")).toEqual(["env"]);
    expect(location().getAll("tag_value")).toEqual(["team\tpay=ments"]);
    await waitFor(() => expect(lastQuery().getAll("tag_value")).toEqual(["team\tpay=ments"]));
    expect(lastQuery().has("tag")).toBe(false);
  });

  it("ticks a value of a key that holds = without splitting it", async () => {
    teamValues([fv("blue", 5)], "a=b");
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("tags")).getByRole("button", { name: /^a=b/ }));
    fireEvent.click(await within(facet("tags")).findByRole("checkbox", { name: /blue/ }));
    await waitFor(() => expect(location().getAll("tag_value")).toEqual(["a=b\tblue"]));
    await waitFor(() => expect(lastQuery().getAll("tag_value")).toEqual(["a=b\tblue"]));
    expect(within(screen.getByRole("list", { name: "Active filters" })).getByText("a=b=blue")).toBeTruthy();
  });

  it("keeps a value's trailing space in the URL, the request and the CSV link", async () => {
    teamValues([fv("pay ", 5)]);
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("tags")).getByRole("button", { name: /^team/ }));
    fireEvent.click(await within(facet("tags")).findByRole("checkbox", { name: /pay/ }));
    await waitFor(() => expect(lastQuery().getAll("tag_value")).toEqual(["team\tpay "]));
    expect(location().getAll("tag_value")).toEqual(["team\tpay "]);
    const csv = new URLSearchParams((screen.getByRole("link", { name: "Export CSV" }).getAttribute("href") ?? "").split("?")[1]);
    expect(csv.getAll("tag_value")).toEqual(["team\tpay "]);
    expect(csv.has("tag")).toBe(false);
  });

  it("links View all to exactly that resource's issues by owner, with no substring search", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView());
    page();
    await screen.findByText("payments-api");
    fireEvent.click(document.querySelector("[data-issues-chip]") as HTMLElement);
    const link = within(document.querySelector("[data-issues-popover]") as HTMLElement).getByRole("link");
    const href = link.getAttribute("href") ?? "";
    expect(href).toBe(`/aws/issues?account=${PROD}&owner=${encodeURIComponent(item().arn)}`);
    expect(new URLSearchParams(href.split("?")[1]).has("q")).toBe(false);
  });
});

describe("AWS Resources: final repairs", () => {
  function twoChips() {
    vi.mocked(api.awsResources).mockResolvedValue(
      listView({
        items: [
          item(),
          item({ arn: "arn:aws:ecs:eu-west-1:333344445555:service/prod/b", id: "service/prod/b", name: "b", issues: { top: "high", count: 1, by_severity: { high: 1 }, capped: false } }),
        ],
      }),
    );
  }

  it("takes Tab from an open chip into the panel's link and Shift+Tab back, and closes when focus leaves both", async () => {
    twoChips();
    page();
    await screen.findByText("payments-api");
    const chip = document.querySelector("[data-issues-chip]") as HTMLElement;
    chip.focus();
    fireEvent.click(chip);
    fireEvent.keyDown(chip, { key: "Tab" });
    const link = within(document.querySelector("[data-issues-popover]") as HTMLElement).getByRole("link");
    expect(document.activeElement).toBe(link);
    fireEvent.keyDown(link, { key: "Tab", shiftKey: true });
    expect(document.activeElement).toBe(chip);
    expect(document.querySelector("[data-issues-popover]")).not.toBeNull();
    fireEvent.blur(chip, { relatedTarget: document.body });
    expect(document.querySelector("[data-issues-popover]")).toBeNull();
  });

  it("keeps one breakdown open at a time", async () => {
    twoChips();
    page();
    await screen.findByText("payments-api");
    const chips = Array.from(document.querySelectorAll("[data-issues-chip]")) as HTMLElement[];
    fireEvent.click(chips[0]);
    fireEvent.click(chips[1]);
    expect(document.querySelectorAll("[data-issues-popover]")).toHaveLength(1);
    expect(chips[0].getAttribute("aria-expanded")).toBe("false");
    expect(chips[1].getAttribute("aria-expanded")).toBe("true");
  });

  it("closes the breakdown when its chip scrolls under the table's header", async () => {
    twoChips();
    page();
    await screen.findByText("payments-api");
    const chip = document.querySelector("[data-issues-chip]") as HTMLElement;
    const box = chip.closest("[data-list-scroll]") as HTMLElement;
    const head = box.querySelector("thead th") as HTMLElement;
    const rect = (top: number, height: number) => ({ top, bottom: top + height, left: 0, right: 100, width: 100, height, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
    box.getBoundingClientRect = () => rect(100, 400);
    head.getBoundingClientRect = () => rect(100, 36);
    chip.getBoundingClientRect = () => rect(200, 20);
    fireEvent.click(chip);
    expect(document.querySelectorAll("[data-issues-popover]")).toHaveLength(1);
    // Still in view: a scroll keeps it open.
    fireEvent.scroll(box);
    expect(document.querySelectorAll("[data-issues-popover]")).toHaveLength(1);
    // Under the sticky header: it closes.
    chip.getBoundingClientRect = () => rect(110, 20);
    fireEvent.scroll(box);
    await waitFor(() => expect(document.querySelectorAll("[data-issues-popover]")).toHaveLength(0));
  });

  it("puts the table in a card that fits the window, with no dot separator in its text", async () => {
    twoChips();
    page();
    await screen.findByText("payments-api");
    const card = document.querySelector("[data-resource-table]") as HTMLElement;
    expect(card.getAttribute("data-list-card")).toBe("viewport");
    expect(card.querySelector("[data-list-scroll] [data-pager]")).toBeNull();
    expect(card.querySelector("[data-pager]")).not.toBeNull();
    expect(document.querySelector("[data-filter-card] [data-filter-scroll]")).not.toBeNull();
    expect(document.body.textContent).not.toMatch(/[·•∙]| \. /);
  });

  it("gives the filter card and the table card the same height on a wide screen: both stretch over the grid row", async () => {
    page();
    await screen.findByText("payments-api");
    const grid = document.querySelector("[data-resources-grid]") as HTMLElement;
    const filters = document.querySelector("[data-filter-card]") as HTMLElement;
    const table = document.querySelector("[data-resource-table]") as HTMLElement;
    expect(filters.parentElement).toBe(grid);
    expect(table.parentElement).toBe(grid);
    expect(grid.className).toContain("lg:grid-rows-[minmax(0,1fr)]");
    for (const card of [filters, table]) expect(card.className.split(/\s+/)).toContain("lg:self-stretch");
    // The filter groups scroll inside the card when they outgrow the row.
    expect(filters.querySelector("[data-filter-scroll]")?.className).toContain("overflow-y-auto");
  });

  it("says No tags, not a lone dash, when no tag key matches the filters", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ facets: { ...listView().facets, tag_keys: [], tag_keys_matching: 0, tag_keys_total: 0, more: {} } }));
    page();
    await screen.findByText("payments-api");
    const tags = document.querySelector('[data-facet="tags"]') as HTMLElement;
    expect(tags.querySelector("[data-tags-empty]")?.textContent).toBe("No tags");
    expect(tags.textContent).not.toContain("—");
  });

  it("still shows a ticked tag key when no key matches", async () => {
    vi.mocked(api.awsResources).mockResolvedValue(listView({ facets: { ...listView().facets, tag_keys: [], tag_keys_matching: 0, tag_keys_total: 0, more: {} } }));
    page("/aws/resources?tag_value=team%09payments");
    await screen.findByText("payments-api");
    expect(facet("tags").querySelector('[data-tag-key="team"]')).not.toBeNull();
  });

  it("sends an empty tag value as key and tab, and names it in the chip", async () => {
    vi.mocked(api.awsResources).mockImplementation(async (q: string) => {
      const p = new URLSearchParams(q);
      const facets = { ...listView().facets, tag_keys: [{ key: "team", count: 38 }], tag_keys_matching: 1, tag_keys_total: 1 };
      return p.getAll("tag_key_values").includes("team") ? listView({ facets: { ...facets, tag_values: { team: [fv("", 3, "")] } } }) : listView({ facets });
    });
    page();
    await screen.findByText("payments-api");
    fireEvent.click(within(facet("tags")).getByRole("button", { name: /^team/ }));
    fireEvent.click(await within(facet("tags")).findByRole("checkbox", { name: /empty/ }));
    await waitFor(() => expect(lastQuery().getAll("tag_value")).toEqual(["team\t"]));
    expect(within(screen.getByRole("list", { name: "Active filters" })).getByText('team=""')).toBeTruthy();
  });

  it("rewrites an old tag= link in place, so Back leaves the page rather than returning to the old link", async () => {
    function Back() {
      const navigate = useNavigate();
      return (
        <button type="button" onClick={() => navigate(-1)}>
          Back
        </button>
      );
    }
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <ToastProvider>
          <MemoryRouter initialEntries={["/start", "/aws/resources?tag=team%3Dpayments"]} initialIndex={1}>
            <Routes>
              <Route path="/aws/resources" element={<AwsResourcesPage />} />
              <Route path="*" element={null} />
            </Routes>
            <LocationProbe />
            <Back />
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );
    await screen.findByText("payments-api");
    await waitFor(() => expect(location().getAll("tag_value")).toEqual(["team\tpayments"]));
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    await waitFor(() => expect(screen.getByTestId("location").textContent).toBe("/start"));
  });
});

describe("AWS Resources: browser gate fixes", () => {
  it("names each scope picker with its visible text (Label in Name)", async () => {
    page(`/aws/resources?account=${PROD}&account=${PLATFORM}`);
    await screen.findByText("payments-api");
    for (const name of ["Accounts", "Regions"]) {
      const button = screen.getByRole("button", { name: new RegExp(`^${name}: `) });
      const visible = (button.textContent ?? "").trim();
      expect(visible).not.toBe("");
      expect(button.getAttribute("aria-label")).toContain(visible);
    }
    expect(screen.getByRole("button", { name: /^Accounts: / }).getAttribute("aria-label")).toBe("Accounts: 2 accounts");
  });

  it("keeps a ticked tag key past the first five in view while the group is collapsed", async () => {
    page("/aws/resources?tag_value=cost-allocation%09x");
    await screen.findByText("payments-api");
    expect(facet("tags").querySelector('[data-tag-key="cost-allocation"]')).not.toBeNull();
  });

  it("keeps no label table of its own: names come from the API", async () => {
    const lib = await import("@/lib/awsResources");
    expect("typeLabel" in lib).toBe(false);
    // Before the first answer a ticked value can only read as itself.
    vi.mocked(api.awsResources).mockResolvedValue(listView({ facets: { ...listView().facets, type: [] } }));
    page("/aws/resources?type=role&tag_key=team");
    await screen.findByText("payments-api");
    expect(within(screen.getByRole("list", { name: "Active filters" })).getByText("role")).toBeTruthy();
  });
  it("keeps the copy button beside the ID, never over it, with the whole cut ID in view", async () => {
    const arn = "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill-worker";
    vi.mocked(api.awsResources).mockResolvedValue(listView({ items: [item({ arn, id: arn })] }));
    page();
    await screen.findByText("payments-api");
    const id = document.querySelector("[data-id]") as HTMLElement;
    const copy = document.querySelector("[data-copy]") as HTMLElement;
    expect(copy.className).not.toContain("absolute");
    expect(copy.className).toContain("shrink-0");
    expect(id.parentElement).toBe(copy.parentElement);
    // The fixed-width cut fits the column beside the button, so nothing is cut again at its end.
    expect((id.querySelector('[aria-hidden="true"]')?.textContent ?? "").length).toBeLessThanOrEqual(26);
  });

  it("names tag key buttons with a space between the key and its count, keeping the visible text", async () => {
    page();
    await screen.findByText("payments-api");
    const button = within(facet("tags")).getByRole("button", { name: "team 38 resources" });
    // Named from its own text, so the visible key and count are in the name as shown.
    expect(button.hasAttribute("aria-label")).toBe(false);
  });
});

