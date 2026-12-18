// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { AwsOverviewPage } from "./AwsOverviewPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { DATA, NETWORK, overviewView, PLATFORM, PROD } from "../shared/estateFixtures";
import { awsAccount, awsSettings } from "../awsFixtures";
import { openPageWarnings } from "@/test-utils/pageWarnings";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsOverview: vi.fn(), awsSettings: vi.fn(), awsTopologySearch: vi.fn() } };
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

beforeEach(() => {
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = (path = "/aws/overview") => renderAwsPage(<AwsOverviewPage />, path, "/aws/overview");

// The text of each separate part in a row's detail line.
function metaParts(row: HTMLElement): string[] {
  return Array.from(row.querySelectorAll("[data-meta] > *")).map((el) => el.textContent ?? "");
}

function number(k: string): HTMLElement {
  const el = document.querySelector(`[data-number="${k}"]`);
  if (!el) throw new Error(`no number ${k}`);
  return el as HTMLElement;
}

describe("AWS Overview", () => {
  it("shows each number once in the summary card, each linking to the page that owns it", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    expect(number("accounts").textContent).toContain("4/4");
    expect(number("act_now").querySelector("a")?.getAttribute("href")).toBe("/aws/issues?tier=act_now");
    expect(number("worth_a_look").querySelector("a")?.getAttribute("href")).toBe("/aws/issues?tier=worth_a_look");
    expect(number("resources").textContent).toContain("3,000");
    expect(number("resources").querySelector("[data-count-label]")).toBeNull();
    expect(number("grouped").textContent).toContain("62%");
    expect(number("people_changes").textContent).toContain("4");
    // The act-now count is not repeated in a heading, chip or sentence.
    const main = document.querySelector("main") as HTMLElement;
    expect(main.textContent?.match(/\b3 act now\b/i)).toBeNull();
  });

  it("puts the one warning behind the top-bar icon, with Details opening coverage", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelector("[data-summary-card] [data-warning-line]")).toBeNull();
    expect(screen.getByRole("button", { name: "1 warning" })).toBeTruthy();
    const lines = (openPageWarnings() as HTMLElement).querySelectorAll("[data-warning-line]");
    expect(lines).toHaveLength(1);
    expect(lines[0].textContent).toContain("Data not complete: 3 sources not read");
    expect(within(lines[0] as HTMLElement).getByRole("link", { name: "Details ›" }).getAttribute("href")).toBe("/aws/coverage");
  });

  it("shows nothing about coverage when the data is complete", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ warning: { not_read: 0 } }));
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelector("[data-warning-line]")).toBeNull();
    expect(document.querySelector("[data-page-warnings]")).toBeNull();
  });

  it("lists at most five issues and four changes by people", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        needs_attention: [...base.needs_attention, { ...base.needs_attention[0], id: "iss-6" }],
        people_changes: [...base.people_changes, { ...base.people_changes[0], id: "ch-4" }, { ...base.people_changes[0], id: "ch-5" }],
      }),
    );
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(5);
    expect(document.querySelectorAll("[data-change]")).toHaveLength(4);
    expect(screen.getAllByText("sg-checkout")[0].tagName).toBe("STRONG");
    // The issue start shows only when it is known.
    expect(document.querySelector('[data-issue="iss-2"]')?.textContent).not.toContain("since");
    expect(document.querySelector('[data-issue="iss-3"]')?.textContent).toContain("since");
  });

  it("shows a loading card first", () => {
    vi.mocked(api.awsOverview).mockReturnValue(new Promise(() => {}));
    page();
    expect(document.querySelector("[data-loading]")).not.toBeNull();
    expect(document.querySelector("[data-summary-card]")).toBeNull();
  });

  it("offers to connect an account when none is configured", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({ summary: { ...overviewView().summary, accounts_total: 0, accounts_read: 0 }, accounts: [], needs_attention: [], people_changes: [] }),
    );
    page();
    expect(await screen.findByText("No AWS account is connected.")).toBeTruthy();
    expect(document.querySelector("[data-summary-card]")).toBeNull();
  });

  it("names the connector off rather than drawing empty numbers", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue({ ...overviewView(), enabled: false });
    page();
    expect(await screen.findByText(/The AWS connector is off/)).toBeTruthy();
  });

  it("reads an account whose inventory was never read as not read, never as 0 resources", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        summary: { ...base.summary, accounts_read: 3, resources_capped: true },
        accounts: base.accounts.map((a) =>
          a.id === DATA ? { ...a, read: "not_read", not_read_reason: "access denied", resources: null, open_issues: null } : a,
        ),
      }),
    );
    page();
    await screen.findByText("Needs attention");
    const row = document.querySelector(`[data-account="${DATA}"]`) as HTMLElement;
    expect(row.getAttribute("data-state")).toBe("not_read");
    expect(row.textContent).toContain("Not read: access denied");
    expect(row.textContent).not.toMatch(/\b0\b/);
    expect(number("resources").querySelector('[aria-hidden="true"]')?.textContent).toBe("3,000+");
    expect(number("resources").textContent).not.toMatch(/more than|not all read/);
  });

  it("adds + to a partly read account's resources only when the server capped them", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        accounts: base.accounts.map((a) =>
          a.id === PROD ? { ...a, read: "partial", resources_capped: false } : a.id === DATA ? { ...a, read: "partial", resources_capped: true } : a,
        ),
      }),
    );
    page();
    await screen.findByText("Needs attention");
    const exact = document.querySelector(`[data-account="${PROD}"] [data-resources]`) as HTMLElement;
    expect(exact.textContent).toBe("1,200");
    const capped = document.querySelector(`[data-account="${DATA}"] [data-resources]`) as HTMLElement;
    expect(capped.querySelector('[aria-hidden="true"]')?.textContent).toMatch(/^[\d,]+\+$/);
    expect(capped.querySelector("[data-count-label]")?.getAttribute("title")).toMatch(/^at least /);
  });

  it("shows a dash, not zero, on every count the server did not read", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        summary: { ...base.summary, accounts_read: 0, act_now: null, worth_a_look: null, resources: null, grouped_share: null, people_changes_24h: null },
        needs_attention: [],
        accounts: base.accounts.map((a) => ({ ...a, read: "not_read", resources: null, open_issues: null })),
        people_changes: [],
      }),
    );
    page();
    await screen.findByText("Needs attention");
    for (const k of ["act_now", "worth_a_look", "resources", "grouped", "people_changes"]) {
      expect(number(k).getAttribute("data-state"), k).toBe("not_read");
      expect(number(k).textContent, k).toContain("—");
      expect(number(k).querySelector("a"), k).toBeNull();
    }
    expect(screen.queryByText("Nothing needs attention")).toBeNull();
    expect(screen.getByText("Not assessed: no account was read")).toBeTruthy();
    expect(screen.getByText("Not read: the change history could not be read")).toBeTruthy();
  });

  it("reads capped counts as N+, named in full for screen readers", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({ summary: { ...overviewView().summary, resources_capped: true, people_changes_capped: true } }),
    );
    page();
    await screen.findByText("Needs attention");
    for (const k of ["resources", "people_changes"]) {
      expect(number(k).getAttribute("data-state")).toBe("capped");
      expect(number(k).querySelector('[aria-hidden="true"]')?.textContent).toMatch(/^[\d,]+\+$/);
      expect(number(k).querySelector(".sr-only")?.textContent).toMatch(/^at least [\d,]+$/);
      expect(number(k).textContent).not.toMatch(/more than|not all read/);
    }
  });

  it("says nothing needs attention without colouring it as fine", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ needs_attention: [] }));
    page();
    const clear = await screen.findByText("Nothing needs attention");
    expect(clear.className).not.toMatch(/sev-ok|green/);
  });

  it("offers a retry when the read fails", async () => {
    vi.mocked(api.awsOverview).mockRejectedValue(new ApiError(500, "boom"));
    page();
    expect(await screen.findByText(/Couldn't load AWS Overview/)).toBeTruthy();
  });

  it("names the missing access on a refusal", async () => {
    vi.mocked(api.awsOverview).mockRejectedValue(new ApiError(403, "forbidden"));
    page();
    expect(await screen.findByText("You don't have access to AWS Overview")).toBeTruthy();
  });

  it("keeps long names in their row and lists 40 accounts", async () => {
    const long = "production-workloads-eu-west-1-payments-and-checkout-platform-account";
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        accounts: Array.from({ length: 40 }, (_, i) => ({
          id: String(100000000000 + i),
          name: i === 0 ? long : `account-${i}`,
          role: i === 0 ? ("hub" as const) : ("spoke" as const),
          read: "read" as const,
          resources: 10 * i,
          resources_capped: false,
          open_issues: i % 3,
        })),
        other_accounts: { count: 12, unknown: 5 },
      }),
    );
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelectorAll("[data-account]")).toHaveLength(40);
    const name = screen.getByText(long);
    // A long name wraps rather than cutting the row's badge or counts.
    expect(name.className).toContain("break-words");
    expect(name.getAttribute("title")).toBe(`${long} (100000000000)`);
    expect(document.querySelector("[data-other-accounts]")?.textContent).toContain("Other accounts: 12 (5 unknown)");
  });

  it("lays out the issue and change detail lines as separate parts with no dot separator", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const issue = document.querySelector('[data-issue="iss-1"]') as HTMLElement;
    const change = document.querySelector("[data-change]") as HTMLElement;
    for (const row of [issue, change]) {
      const line = row.querySelector("[data-meta]") as HTMLElement;
      expect(line.textContent).not.toMatch(/[·•∙]/);
      expect(row.textContent).not.toMatch(/[·•∙]| \. /);
      expect(line.children.length).toBeGreaterThan(1);
      for (const part of Array.from(line.children)) expect(part.textContent?.trim()).not.toBe("");
    }
    expect(metaParts(change)).toHaveLength(3);
  });

  it("names accounts in the issue rows by their account name", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const row = document.querySelector('[data-issue="iss-3"]') as HTMLElement;
    expect(metaParts(row).slice(0, 2)).toEqual(["prod", "eu-west-1"]);
    expect(row.textContent).not.toContain(PROD);
    expect(document.querySelector(`[data-account="${NETWORK}"]`)?.textContent).toContain("Hub");
  });

  it("draws an unknown issue severity in the info style with its raw word", async () => {
    const base = overviewView();
    const unknown = { ...base.needs_attention[0], severity: "urgent" } as unknown as (typeof base.needs_attention)[number];
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ needs_attention: [unknown] }));
    page();
    await screen.findByText("Needs attention");
    const pill = document.querySelector('[data-severity="urgent"]') as HTMLElement;
    expect(pill.textContent).toBe("urgent");
    expect(pill.className).toContain("text-sev-info");
    expect(pill.className).toContain("bg-sev-info/15");
  });
});

describe("AWS Overview scope and places", () => {
  beforeEach(() => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsSettings).mockResolvedValue(
      awsSettings({
        accounts: [
          awsAccount({ account_id: NETWORK, display_name: "network" }),
          awsAccount({ account_id: PROD, display_name: "prod", regions: { selected: ["eu-west-1", "us-east-1"], enabled: 2, not_enabled: [] } }),
        ],
      }),
    );
  });

  it("reads the Overview over the account and Region the URL names", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page(`/aws/overview?account=${PROD}&region=eu-west-1`);
    await screen.findByText("Needs attention");
    expect(api.awsOverview).toHaveBeenCalledWith({ account: PROD, region: "eu-west-1" });
  });

  it("lists the Regions holding resources, not Settings' Regions, and keeps a selected Region listed", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue({ ...overviewView(), regions: ["ap-south-1"] });
    page("/aws/overview?region=eu-central-1");
    await screen.findByText("Needs attention");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["2 regions", "ap-south-1 Mumbai", "eu-central-1 Frankfurt"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("never offers global or unknown, which the Overview cannot be read for, even if the server lists them", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue({ ...overviewView(), regions: ["ap-south-1", "global", "unknown"] });
    page();
    await screen.findByText("Needs attention");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["1 region", "ap-south-1 Mumbai"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("labels the Region picker All, not 0 regions, before the first answer", async () => {
    vi.mocked(api.awsOverview).mockReturnValue(new Promise(() => {}));
    page();
    await waitFor(() => expect(api.awsOverview).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("labels the Region picker All, not 0 regions, when the Overview fails to load", async () => {
    vi.mocked(api.awsOverview).mockRejectedValue(new ApiError(500, "boom"));
    page();
    await screen.findByText(/Couldn't load AWS Overview/);
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("narrows to one account from the Accounts picker", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue({ ...overviewView(), regions: ["eu-west-1"] });
    page();
    await screen.findByText("Needs attention");
    expect(api.awsOverview).toHaveBeenCalledWith({ account: undefined, region: undefined });
    await waitFor(() => expect(screen.getByRole("button", { name: /^Accounts: / }).textContent).toContain("All 2"));
    fireEvent.click(screen.getByRole("button", { name: /^Accounts: / }));
    // Each option is the account's name with its ID as a muted second part: no parentheses, no separator.
    const accountList = screen.getByRole("listbox");
    expect(accountList.textContent).not.toMatch(/[·•∙()]| — /);
    const prod = await screen.findByRole("option", { name: `prod ${PROD}` });
    expect(prod.querySelector("[data-option-detail]")?.textContent).toBe(PROD);
    fireEvent.mouseDown(prod);
    await waitFor(() => expect(api.awsOverview).toHaveBeenLastCalledWith({ account: PROD, region: undefined }));
    const accountButton = screen.getByRole("button", { name: `Accounts: prod ${PROD}` });
    expect(accountButton.textContent).toBe(`prod ${PROD}`);
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    fireEvent.mouseDown(await screen.findByRole("option", { name: "eu-west-1 Ireland" }));
    await waitFor(() => expect(api.awsOverview).toHaveBeenLastCalledWith({ account: PROD, region: "eu-west-1" }));
  });

  it("shows the issue's place line and the account's role as a short chip", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const iss1 = metaParts(document.querySelector('[data-issue="iss-1"]') as HTMLElement);
    expect(iss1.slice(0, 2)).toEqual(["platform", "cluster ci-eks"]);
    expect(iss1[iss1.length - 1]).toMatch(/^since /);
    expect(metaParts(document.querySelector('[data-issue="iss-4"]') as HTMLElement)).toEqual(["data", "$1,840 a month"]);
    const hub = document.querySelector(`[data-account="${NETWORK}"] [data-role-chip]`) as HTMLElement;
    expect(hub.textContent).toBe("Hub");
    // The long transit text stays out of the row; the chip's tooltip keeps it.
    expect(document.querySelector(`[data-account="${NETWORK}"]`)?.textContent).not.toContain("transit gateway");
    expect(hub.getAttribute("title")).toBe("Hub, transit gateway");
    expect(document.querySelector(`[data-account="${PLATFORM}"] [data-role-chip]`)?.textContent).toBe("Spoke");
  });

  it("searches resources over the scope", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    vi.mocked(api.awsTopologySearch).mockResolvedValue({ enabled: true, items: [], capped: false });
    page(`/aws/overview?account=${PROD}`);
    await screen.findByText("Needs attention");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search resources" }), { target: { value: "checkout" } });
    fireEvent.submit(screen.getByRole("search"));
    expect(await screen.findByText("No resource matches")).toBeTruthy();
    expect(api.awsTopologySearch).toHaveBeenCalledWith({ q: "checkout", account: PROD, region: undefined });
  });

  it("lays out a search result's detail line as separate parts with no dot separator", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    vi.mocked(api.awsTopologySearch).mockResolvedValue({
      enabled: true,
      capped: false,
      items: [{ ref: "r1", name: "checkout-web", type: "s3:bucket", service: "s3", account: PROD, region: "eu-west-1" }],
    });
    page();
    await screen.findByText("Needs attention");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search resources" }), { target: { value: "checkout" } });
    fireEvent.submit(screen.getByRole("search"));
    const option = await screen.findByRole("option", { name: /checkout-web/ });
    expect(option.textContent).not.toMatch(/[·•∙]| \. /);
    const parts = metaParts(option);
    expect(parts).toHaveLength(3);
    expect(parts.slice(1)).toEqual(["prod", "eu-west-1"]);
  });
});

describe("AWS Overview grouped share and not-read reasons", () => {
  it("shows a plain dash for the grouped share when no resource exists, apart from not read", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ summary: { ...base.summary, resources: 0, grouped_share: null } }));
    page();
    await screen.findByText("Needs attention");
    const grouped = document.querySelector('[data-number="grouped"]') as HTMLElement;
    expect(grouped.getAttribute("data-state")).toBe("read");
    expect(grouped.querySelector("dd")?.textContent).toBe("—");
    expect(grouped.querySelector("a")).toBeNull();
  });

  it("reads the grouped share as not read when the resource count is not known", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ summary: { ...base.summary, resources: null, grouped_share: null } }));
    page();
    await screen.findByText("Needs attention");
    const grouped = document.querySelector('[data-number="grouped"]') as HTMLElement;
    expect(grouped.getAttribute("data-state")).toBe("not_read");
    expect(grouped.querySelector("a")).toBeNull();
  });

  it.each([
    ["not_read_yet", "Not read yet"],
    ["denied", "Access denied"],
    ["throttled", "AWS throttled the read"],
    ["credentials_invalid", "Credentials not accepted"],
    ["not_checked", "Not checked"],
    ["something_new", "Not read (see Settings)"],
  ])("names the not-read reason %s in plain words", async (reason, words) => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({ accounts: base.accounts.map((a) => (a.id === DATA ? { ...a, read: "not_read", not_read_reason: reason, resources: null, open_issues: null } : a)) }),
    );
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelector(`[data-account="${DATA}"] [data-not-read]`)?.textContent).toBe(words);
  });
});

describe("AWS Overview counts over accounts not all read", () => {
  it("reads capped tier counts as N+ and a capped share as the bare percent, in the number style", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        summary: { ...base.summary, act_now: 0, act_now_capped: true, worth_a_look: 2, worth_a_look_capped: true, grouped_share_capped: true },
      }),
    );
    page();
    await screen.findByText("Needs attention");
    const n = (k: string) => document.querySelector(`[data-number="${k}"]`) as HTMLElement;
    expect(n("act_now").getAttribute("data-state")).toBe("capped");
    expect(n("act_now").querySelector('[aria-hidden="true"]')?.textContent).toBe("0+");
    expect(n("act_now").querySelector("dd")?.className).toContain("text-ink-50");
    expect(n("worth_a_look").querySelector('[aria-hidden="true"]')?.textContent).toBe("2+");
    expect(n("grouped").getAttribute("data-state")).toBe("capped");
    expect(n("grouped").querySelector('[aria-hidden="true"]')?.textContent).toBe("62%");
    for (const k of ["act_now", "worth_a_look", "grouped"]) {
      expect(n(k).querySelector('[aria-hidden="true"]')?.textContent, k).not.toMatch(/more than|not all read/);
    }
  });

  it("keeps an exact 0 when nothing is capped", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ summary: { ...base.summary, act_now: 0, worth_a_look: 0 } }));
    page();
    await screen.findByText("Needs attention");
    const act = document.querySelector('[data-number="act_now"]') as HTMLElement;
    expect(act.getAttribute("data-state")).toBe("read");
    expect(act.querySelector("dd")?.textContent).toBe("0");
  });

  it("keeps a partly read account's open issues exact unless the server capped them", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        accounts: base.accounts.map((a) =>
          a.id === PROD ? { ...a, read: "partial", open_issues: 4, open_issues_capped: true } : a.id === DATA ? { ...a, read: "partial", not_read_reason: "first_read_in_progress", open_issues: 0 } : a,
        ),
      }),
    );
    page();
    await screen.findByText("Needs attention");
    const prod = document.querySelector(`[data-account="${PROD}"] [data-issues]`) as HTMLElement;
    expect(prod.querySelector('[aria-hidden="true"]')?.textContent).toBe("4+");
    expect(prod.querySelector(".sr-only")?.textContent).toBe("at least 4");
    expect(screen.getByRole("link", { name: "at least 4" }).getAttribute("href")).toBe(`/aws/issues?account=${PROD}`);
    // Partial for another reason, its uncapped count stays exact.
    const data = document.querySelector(`[data-account="${DATA}"] [data-issues]`) as HTMLElement;
    expect(data.textContent).not.toContain("+");
    // A fully read account keeps its exact count.
    expect(document.querySelector(`[data-account="${NETWORK}"] [data-issues]`)?.textContent).toBe("1");
  });

  it("names a capped Grouped share in its tooltip and for screen readers, not on screen", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ summary: { ...base.summary, grouped_share: 76, grouped_share_capped: true } }));
    page();
    await screen.findByText("Needs attention");
    const grouped = document.querySelector('[data-number="grouped"]') as HTMLElement;
    expect(grouped.querySelector('[aria-hidden="true"]')?.textContent).toBe("76%");
    const named = grouped.querySelector("[data-count-label]") as HTMLElement;
    expect(named.getAttribute("title")).toBe("76%, from accounts not all read");
    expect(named.querySelector(".sr-only")?.textContent).toBe("76%, from accounts not all read");
    expect(screen.getByRole("link", { name: "76%, from accounts not all read" }).getAttribute("href")).toBe("/aws/topology?level=groups");
  });

  it("shows an account in its first read with its capped counts and the reason", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({ accounts: base.accounts.map((a) => (a.id === DATA ? { ...a, read: "partial", not_read_reason: "first_read_in_progress", resources_capped: true } : a)) }),
    );
    page();
    await screen.findByText("Needs attention");
    const row = document.querySelector(`[data-account="${DATA}"]`) as HTMLElement;
    expect(row.querySelector("[data-partial-reason]")?.textContent).toBe("First read in progress");
    expect(row.querySelector("[data-resources] [aria-hidden=\"true\"]")?.textContent).toBe("900+");
  });

  it("counts the Regions the scope reads", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ regions: ["eu-west-1", "us-east-1", "ap-south-1"] }));
    page();
    await screen.findByText("Needs attention");
    expect(screen.getByRole("button", { name: /^Regions: / }).textContent).toContain("3 regions");
  });
});

describe("AWS Overview at phone width", () => {
  it("lists every account at 390, the unread one included, with no cap on the card's height", async () => {
    const base = overviewView();
    vi.mocked(api.awsOverview).mockResolvedValue(
      overviewView({
        accounts: [
          ...base.accounts,
          { id: "123400000005", name: "sandbox-shared-services-experiments-eu", role: "", read: "not_read", not_read_reason: "assume_role_failed", resources: null, resources_capped: false, open_issues: null },
        ],
      }),
    );
    page();
    await screen.findByText("Needs attention");
    expect(document.querySelectorAll("[data-account]")).toHaveLength(5);
    // Below the sm breakpoint (390 px) nothing caps the list: the height cap and inner scroll apply from sm up only.
    const scroll = document.querySelector("[data-accounts-scroll]") as HTMLElement;
    const classes = scroll.className.split(/\s+/);
    expect(classes.filter((c) => c.startsWith("max-h-") || c === "overflow-auto")).toEqual([]);
    expect(classes).toContain("sm:max-h-[26rem]");
    expect(document.querySelector('[data-account="123400000005"]')?.textContent).toContain("Read role could not be assumed");
  });

  it("draws a capped account's resources as one short figure with no words under it", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ accounts: overviewView().accounts.map((a) => ({ ...a, read: "partial", resources_capped: true })) }));
    page();
    await screen.findByText("Needs attention");
    const cell = document.querySelector(`[data-account="${PROD}"] [data-resources]`) as HTMLElement;
    expect(cell.querySelector('[aria-hidden="true"]')?.textContent).toBe("1,200+");
    expect(cell.querySelector(".sr-only")?.textContent).toBe("at least 1,200");
    expect(cell.querySelectorAll("span.block")).toHaveLength(0);
  });
});


describe("AWS Overview Resources card and layout", () => {
  function card(): HTMLElement {
    const el = document.querySelector('[data-section="resources"]');
    if (!el) throw new Error("no Resources card");
    return el as HTMLElement;
  }

  it("lists the top six types with plain counts, then + N more types", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const rows = Array.from(card().querySelectorAll("[data-resource-type]")) as HTMLElement[];
    expect(rows.map((r) => r.getAttribute("data-resource-type"))).toEqual(["ec2:instance", "security-group", "iam:role", "s3:bucket", "ebs:volume", "lambda:function"]);
    expect(rows[0].textContent).toBe("EC2 instance640");
    expect(card().querySelector("[data-more-types]")?.textContent).toContain("+ 3 more types");
    // A plain list: no bars.
    expect(card().querySelector('[role="progressbar"], [data-bar]')).toBeNull();
  });

  it("links All resources and the rest to the Resources page with the current scope", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page(`/aws/overview?account=${PROD}&region=eu-west-1`);
    await screen.findByText("Needs attention");
    const want = `/aws/resources?account=${PROD}&region=eu-west-1`;
    expect(within(card()).getByRole("link", { name: "All resources ›" }).getAttribute("href")).toBe(want);
    expect(card().querySelector("[data-more-types]")?.getAttribute("href")).toBe(want);
  });

  it("draws no numbers when no account was read", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ resource_types: null }));
    page();
    await screen.findByText("Needs attention");
    expect(card().querySelector("[data-resource-type]")).toBeNull();
    expect(card().querySelector("[data-not-read]")).not.toBeNull();
    expect(card().textContent).not.toMatch(/\d/);
  });

  it("marks a partial count with + and one warning behind the top-bar icon", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView({ summary: { ...overviewView().summary, resources_capped: true } }));
    page();
    await screen.findByText("Needs attention");
    const first = card().querySelector("[data-resource-type]") as HTMLElement;
    expect(first.querySelector('[aria-hidden="true"]')?.textContent).toBe("640+");
    expect(first.querySelector("[data-count-label]")?.getAttribute("data-count-label")).toBe("at least 640");
    expect(card().querySelectorAll("[data-partial]")).toHaveLength(0);
    const partial = (openPageWarnings() as HTMLElement).querySelectorAll("[data-partial]");
    expect(partial).toHaveLength(1);
    expect(partial[0].textContent).toBe("Resource counts: accounts not all read");
  });

  it("sums, shown rows and the rest together, to the summary's Resources figure", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const num = (t: string | null | undefined) => Number((t ?? "").replace(/[^0-9]/g, ""));
    const shown = Array.from(card().querySelectorAll("[data-resource-type] td:last-child")).reduce((n, td) => n + num(td.textContent), 0);
    const rest = num(card().querySelector("[data-more-types]")?.getAttribute("data-rest-resources"));
    expect(shown + rest).toBe(num(number("resources").textContent));
    expect(card().querySelector("[data-more-types]")?.getAttribute("title")).toBe("470 resources in 3 more types");
  });

  it("lays out Needs attention beside Resources, then Accounts beside Changes by people, in equal-height rows", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    const rows = Array.from(document.querySelectorAll("[data-overview-row]")) as HTMLElement[];
    expect(rows.map((r) => Array.from(r.children).map((c) => c.getAttribute("data-section")))).toEqual([
      ["needs-attention", "resources"],
      ["accounts", "people-changes"],
    ]);
    for (const r of rows) {
      expect(r.className).toContain("grid");
      expect(r.className).toContain("items-stretch");
    }
    // The summary card comes first, unchanged.
    const summary = document.querySelector("[data-summary-card]") as HTMLElement;
    expect(summary.compareDocumentPosition(rows[0]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("uses no dot separator anywhere on the page", async () => {
    vi.mocked(api.awsOverview).mockResolvedValue(overviewView());
    page();
    await screen.findByText("Needs attention");
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
  });
});
