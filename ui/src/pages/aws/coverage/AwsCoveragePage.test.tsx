// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { offRegions, type CoverageRow, type SlowedRead } from "@/lib/awsEstate";
import { AwsCoveragePage } from "./AwsCoveragePage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { awsAccount, awsSettings } from "../awsFixtures";
import { costView, coverageView, DATA, NETWORK, PLATFORM, PROD } from "../shared/estateFixtures";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsCoverage: vi.fn(), awsSettings: vi.fn(), recheckAwsAccount: vi.fn(), awsCollectionCost: vi.fn() } };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

vi.mock("@/lib/clipboard", () => ({ copyText: vi.fn(async () => true) }));

beforeEach(() => {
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
  vi.mocked(api.recheckAwsAccount).mockResolvedValue(undefined);
  vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...costView(), budgets: [] });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const page = () => renderAwsPage(<AwsCoveragePage />, "/aws/coverage");

describe("AWS Coverage", () => {
  it("lists the gaps by outcome: only Not read and Capped carry a warning mark", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    await screen.findByText("Function URL auth");
    const notRead = document.querySelector('[data-section="not-read"]') as HTMLElement;
    const capped = document.querySelector('[data-section="capped"]') as HTMLElement;
    const off = document.querySelector('[data-section="off-in-aws"]') as HTMLElement;
    expect(notRead.querySelector("h2 svg")).not.toBeNull();
    expect(capped.querySelector("h2 svg")).not.toBeNull();
    expect(off.querySelector("h2 svg")).toBeNull();
    expect(notRead.querySelectorAll('[data-outcome="not_read"]')).toHaveLength(3);
    expect(capped.querySelectorAll('[data-outcome="capped"]')).toHaveLength(1);
    expect(off.querySelectorAll('[data-outcome="off_in_aws"]')).toHaveLength(4);
    // No coverage warning line on the coverage page itself.
    expect(document.querySelector("[data-warning-line]")).toBeNull();
  });

  it("lists the server's Regions, not Settings' Regions, and keeps a selected Region listed", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsCoverage).mockResolvedValue({ ...coverageView(), regions: ["ap-south-1", "eu-central-1"] });
    renderAwsPage(<AwsCoveragePage />, "/aws/coverage?region=sa-east-1");
    await screen.findByText("Function URL auth");
    // The closed picker shows the option's label; its name reads naturally.
    const picker = screen.getByRole("button", { name: "Regions: sa-east-1 São Paulo" });
    expect(picker.textContent).toBe("sa-east-1 São Paulo");
    fireEvent.click(picker);
    const list = await screen.findByRole("listbox");
    // The list is named for what it holds; the value is the button's to say.
    expect(list.getAttribute("aria-label")).toBe("Regions");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["3 regions", "ap-south-1 Mumbai", "eu-central-1 Frankfurt", "sa-east-1 São Paulo"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("never offers global or unknown, which coverage cannot be read for, even if the server lists them", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsCoverage).mockResolvedValue({ ...coverageView(), regions: ["ap-south-1", "global", "unknown"] });
    renderAwsPage(<AwsCoveragePage />, "/aws/coverage");
    await screen.findByText("Function URL auth");
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["1 region", "ap-south-1 Mumbai"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("labels the Region picker All, not 0 regions, before the first answer", async () => {
    vi.mocked(api.awsCoverage).mockReturnValue(new Promise(() => {}));
    renderAwsPage(<AwsCoveragePage />, "/aws/coverage");
    await waitFor(() => expect(api.awsCoverage).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("counts a denial across four accounts as one row, with how much was read", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    const title = await screen.findByText("Function URL auth");
    const row = title.closest("li") as HTMLElement;
    expect(row.querySelector("[data-line]")?.textContent).toBe("28 of 35 read, denied in all 4 accounts");
    expect(row.querySelector("[data-hides]")?.textContent).toBe("Hides: whether those functions are public");
  });

  it("reads a capped row as N+ read, with the budget link", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    const title = await screen.findByText("Inspector in platform");
    const row = title.closest("li") as HTMLElement;
    expect(row.textContent).toContain("3,000+ read, known exploited ones first");
    expect(within(row).getByRole("link", { name: "Budget in Settings ›" }).getAttribute("href")).toBe("/aws/settings#budget-findings");
  });

  describe("Budget in Settings lands on the budget that capped the row", () => {
    const capped = (source: string): CoverageRow => ({ source, outcome: "capped", reason: "capped", accounts: [PLATFORM], seen: 500 });
    const href = async (source: string) => {
      vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ capped: [capped(source)] }));
      page();
      const row = await waitFor(() => {
        const el = document.querySelector('[data-outcome="capped"]') as HTMLElement | null;
        expect(el).not.toBeNull();
        return el as HTMLElement;
      });
      return within(row).getByRole("link", { name: "Budget in Settings ›" }).getAttribute("href");
    };

    it("sends a change-feed row to the Changes budget row", async () => {
      expect(await href("cloudtrail")).toBe("/aws/settings#budget-changes");
    });

    it("follows the budget the server says capped the source", async () => {
      const budgets = costView().budgets.map((b) => (b.source === "health" ? { ...b, reached: true, coverage_sources: ["elbv2"] } : b));
      vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...costView(), budgets });
      await href("elbv2");
      // The cost answer may land after the row: the link moves to the budget row once it does.
      const row = document.querySelector('[data-outcome="capped"]') as HTMLElement;
      await waitFor(() => expect(within(row).getByRole("link", { name: "Budget in Settings ›" }).getAttribute("href")).toBe("/aws/settings#budget-health"));
    });

    it("opens the card when no budget is known for the source", async () => {
      expect(await href("ec2")).toBe("/aws/settings#collection-cost");
    });
  });

  it("shows each cause of a capped row on its own line, under the read count", async () => {
    const causes = [
      "Most changes in ap-southeast-5 are denied CreateLogStream calls from one role",
      "Most changes in us-east-1 are AssumeRole calls from one service",
    ];
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({ capped: [{ source: "cloudtrail", operation: "LookupEvents", outcome: "capped", reason: "capped", accounts: [PLATFORM], seen: 500, causes }] }),
    );
    page();
    const capped = await waitFor(() => {
      const el = document.querySelector('[data-outcome="capped"]') as HTMLElement | null;
      expect(el).not.toBeNull();
      return el as HTMLElement;
    });
    const lines = Array.from(capped.querySelectorAll("[data-cause]")).map((el) => el.textContent);
    expect(lines).toEqual(causes);
    const countLine = capped.querySelector("[data-line]") as HTMLElement;
    expect(countLine.compareDocumentPosition(capped.querySelector("[data-cause]") as HTMLElement) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(capped.textContent).not.toContain("Cause");
    // Screen readers get the sentence as part of the row: no hidden wrapper.
    expect(capped.textContent).toContain(causes[0]);
    expect(within(capped).getByText(causes[1]).closest("[aria-hidden]")).toBeNull();
  });

  it("shows no cause line on a capped row without causes", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({ capped: [{ source: "inspector2", outcome: "capped", reason: "capped", accounts: [PLATFORM], seen: 3000, causes: [] }] }),
    );
    page();
    const row = (await screen.findByText("Inspector in platform")).closest("li") as HTMLElement;
    expect(row.querySelectorAll("[data-cause]")).toHaveLength(0);
    expect(row.textContent).toBe("Inspector in platform3,000+ readBudget in Settings ›");
  });

  it("shows no cause line when the server leaves causes out", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    const row = (await screen.findByText("Inspector in platform")).closest("li") as HTMLElement;
    expect(row.querySelectorAll("[data-cause]")).toHaveLength(0);
  });

  async function cappedWith(causes: string[], budget?: string): Promise<HTMLElement> {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({ capped: [{ source: "cloudtrail", operation: "LookupEvents", outcome: "capped", reason: "capped", accounts: [PLATFORM], seen: 500, causes, budget }] }),
    );
    page();
    return waitFor(() => {
      const el = document.querySelector('[data-outcome="capped"]') as HTMLElement | null;
      expect(el).not.toBeNull();
      return el as HTMLElement;
    });
  }

  it("shows a single cause as given, with no fold", async () => {
    const row = await cappedWith(["Most changes in eu-west-1 are PutObject calls from one role"]);
    expect(Array.from(row.querySelectorAll("[data-cause]")).map((el) => el.textContent)).toEqual([
      "Most changes in eu-west-1 are PutObject calls from one role",
    ]);
    expect(row.querySelector("[data-cause-more]")).toBeNull();
  });

  it("shows the first two causes and +N for the rest", async () => {
    const row = await cappedWith(["First cause", "Second cause", "Third cause"]);
    expect(Array.from(row.querySelectorAll("[data-cause]")).map((el) => el.textContent)).toEqual(["First cause", "Second cause"]);
    expect(row.querySelector("[data-cause-more]")?.textContent).toBe("+1");
    expect(row.textContent).not.toContain("Third cause");
  });

  it("renders a cause with markup as literal text", async () => {
    const row = await cappedWith(["Most changes are <b>bold</b> calls"]);
    const cause = row.querySelector("[data-cause]") as HTMLElement;
    expect(cause.textContent).toBe("Most changes are <b>bold</b> calls");
    expect(cause.querySelector("b")).toBeNull();
  });

  it("shows causes on a not read row too", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({
        not_read: [{ source: "cloudtrail", operation: "LookupEvents", outcome: "not_read", reason: "throttled", accounts: [PLATFORM], causes: ["One busy caller"] }],
      }),
    );
    page();
    const row = await waitFor(() => {
      const el = document.querySelector('[data-outcome="not_read"]') as HTMLElement | null;
      expect(el).not.toBeNull();
      return el as HTMLElement;
    });
    expect(Array.from(row.querySelectorAll("[data-cause]")).map((el) => el.textContent)).toEqual(["One busy caller"]);
  });

  describe("Raise calls per day", () => {
    const held = "Writes in eu-west-1 fill its polls; daily call budget reached; reads resume as older calls age out";
    const floorsOver = "Writes in eu-west-1 fill its polls; daily call budget too small for the health and change-feed reads alone";

    it.each([
      ["daily_call_budget", held],
      ["daily_call_budget_floors", floorsOver],
    ])("links a capped row with budget %s to the calls-per-day setting, once, and to no other Settings row", async (budget, cause) => {
      const row = await cappedWith([cause, held], budget);
      const link = within(row).getByRole("link", { name: "Raise calls per day for platform" });
      expect(link.textContent).toBe("Raise calls per day ›");
      expect(link.getAttribute("href")).toBe("/aws/settings#calls-per-day");
      link.focus();
      expect(document.activeElement).toBe(link);
      expect(row.querySelectorAll("[data-raise-calls]")).toHaveLength(1);
      // One Settings link per row: the budget link gives way to the calls-per-day one.
      expect(within(row).queryByRole("link", { name: /Budget in Settings/ })).toBeNull();
      expect(within(row).getAllByRole("link")).toHaveLength(1);
    });

    it("puts the one Settings link of every capped row in the same column", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(
        coverageView({
          capped: [
            { source: "cloudtrail", operation: "LookupEvents", outcome: "capped", reason: "capped", accounts: [PLATFORM], seen: 500, causes: [held], budget: "daily_call_budget" },
            { source: "cloudtrail", operation: "LookupEvents", outcome: "capped", reason: "capped", accounts: [DATA], seen: 500, causes: ["Most changes in us-east-1 are PutObject calls from one role"] },
          ],
        }),
      );
      page();
      const rows = await waitFor(() => {
        const els = [...document.querySelectorAll<HTMLElement>('[data-outcome="capped"]')];
        expect(els).toHaveLength(2);
        return els;
      });
      const links = rows.map((r) => [...r.querySelectorAll("a")]);
      expect(links.map((l) => l.map((a) => a.textContent))).toEqual([["Raise calls per day ›"], ["Budget in Settings ›"]]);
      for (const [i, row] of rows.entries()) {
        const column = row.querySelector("[data-row-link]") as HTMLElement;
        expect(column.parentElement).toBe(row);
        expect(column.contains(links[i][0])).toBe(true);
      }
      // The row is a two-column grid from tablet width up, so the link never wraps under long text.
      expect(rows[0].className).toBe(rows[1].className);
      expect(rows[0].className).toContain("md:grid-cols-[minmax(0,1fr)_auto]");
    });

    it("is hidden on a row without the budget code, whatever its causes say", async () => {
      const row = await cappedWith([held]);
      expect(row.querySelector("[data-raise-calls]")).toBeNull();
      expect(within(row).queryByRole("link", { name: /Raise calls per day/ })).toBeNull();
    });

    it("is hidden for a budget code this page does not know", async () => {
      const row = await cappedWith(["Most changes in eu-west-1 are PutObject calls from one role"], "page_budget");
      expect(row.querySelector("[data-raise-calls]")).toBeNull();
    });

    it("is hidden on a capped row without causes", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
      page();
      await screen.findByText("Inspector in platform");
      expect(document.querySelector("[data-raise-calls]")).toBeNull();
    });

    it("links a not read row the daily call budget limits", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(
        coverageView({
          not_read: [{ source: "cloudtrail", operation: "LookupEvents", outcome: "not_read", reason: "throttled", accounts: [PLATFORM], causes: [held], budget: "daily_call_budget" }],
        }),
      );
      page();
      const row = await waitFor(() => {
        const el = document.querySelector('[data-outcome="not_read"]') as HTMLElement | null;
        expect(el).not.toBeNull();
        return el as HTMLElement;
      });
      expect(within(row).getByRole("link", { name: "Raise calls per day for platform" }).getAttribute("href")).toBe("/aws/settings#calls-per-day");
    });
  });

  it("names the check Off in AWS can't run, never as a warning", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    await screen.findByText("Function URL auth");
    const off = document.querySelector('[data-section="off-in-aws"]') as HTMLElement;
    expect(off.textContent).toContain("Can't run: image and package findings");
    expect(off.textContent).toContain("network and prod");
    expect(off.textContent).toContain("10 of 19, all 4 accounts");
    expect(off.className).not.toMatch(/sev-/);
  });

  it("folds the answers that are not gaps, with Not set as unknown while the server cannot count it", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    await screen.findByText("Function URL auth");
    const fold = screen.getByRole("button", { name: /Not gaps \(3\)/ });
    expect(fold.getAttribute("aria-expanded")).toBe("false");
    expect(fold.textContent).toContain("Not set: unknown, 7 services not offered, 16 Regions not turned on");
    // An unknown count is never shown as zero.
    expect(fold.textContent).not.toMatch(/\b0\b/);
  });

  it("shows the fix and copies it", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    const { copyText } = await import("@/lib/clipboard");
    page();
    await screen.findByText("Function URL auth");
    fireEvent.click(screen.getByRole("button", { name: "Show the fix for Function URL auth" }));
    const fix = document.querySelector("[data-fix]") as HTMLElement;
    expect(fix.textContent).toContain('"Action": "lambda:ListFunctionUrlConfigs"');
    fireEvent.click(within(fix).getByRole("button", { name: /Copy fix/ }));
    await waitFor(() => expect(copyText).toHaveBeenCalledWith(expect.stringContaining("lambda:ListFunctionUrlConfigs")));
  });

  it("names an account that could not be read at all", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({
        summary: { ...coverageView().summary, accounts_read: 3 },
        not_read: [{ source: "account", outcome: "not_read", reason: "denied", detail: "assume_role_failed", accounts: [DATA] }],
      }),
    );
    page();
    const title = await screen.findByText("data");
    expect(title.closest("li")?.textContent).toContain("Read role could not be assumed");
    expect(document.querySelector('[data-number="accounts"]')?.textContent).toContain("3/4");
  });

  it("says every source was read when there is no gap", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({
        summary: { accounts_read: 4, accounts_total: 4, not_read: 0, capped: 0, off_in_aws: 0 },
        not_read: [],
        capped: [],
        off_in_aws: [],
        not_gaps: { services_not_offered: 0, regions_not_enabled: 0 },
      }),
    );
    page();
    expect(await screen.findByText("Every source was read")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Not gaps/ })).toBeNull();
  });

  it("reads every account again from Read again", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
    page();
    await screen.findByText("Function URL auth");
    const button = screen.getByRole("button", { name: "Read again" });
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(button);
    await waitFor(() => expect(api.recheckAwsAccount).toHaveBeenCalledTimes(4));
  });

  it("shows loading, then the error with a retry", async () => {
    vi.mocked(api.awsCoverage).mockRejectedValue(new ApiError(500, "boom"));
    page();
    expect(document.querySelector(".sk")).not.toBeNull();
    expect(await screen.findByText(/Couldn't load AWS Coverage/)).toBeTruthy();
  });

  it("offers to connect an account when none is configured", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(
      coverageView({ summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 }, not_read: [], capped: [], off_in_aws: [] }),
    );
    page();
    expect(await screen.findByText("No AWS account is connected.")).toBeTruthy();
  });

  describe("kept judgements", () => {
    const note = (source: string, accounts: string[], because = "inventory_not_current", text = "Judgement kept from 2026-11-22 08:00 UTC: database inventory not current.") => ({
      source,
      accounts,
      kept_from: "2026-11-22T08:00:00Z",
      because,
      note: text,
    });
    const quiet = (el: Element) => {
      expect(el.querySelector("svg")).toBeNull();
      expect(el.className).not.toMatch(/sev-/);
      expect(el.className).toContain("text-ink-300");
    };

    it("shows a note on its source's row, as quiet text with account names", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(
        coverageView({ notes: [note("lambda", [PROD, DATA], "changes_not_read", "Judgement kept from 2026-11-22 08:00 UTC: <b>changes</b> not read.")] }),
      );
      page();
      await screen.findByText("Function URL auth");
      const row = document.querySelector('[data-row="lambda"]') as HTMLElement;
      const line = row.querySelector('[data-note="changes_not_read"]') as HTMLElement;
      // The accounts sit apart from the sentence with a gap, never after a dot.
      expect(line.textContent).toBe("Judgement kept from 2026-11-22 08:00 UTC: <b>changes</b> not read.prod and data");
      expect((line.lastElementChild as HTMLElement).textContent).toBe("prod and data");
      expect((line.lastElementChild as HTMLElement).className).toContain("ml-3");
      expect(line.querySelector("b")).toBeNull();
      quiet(line);
      expect(document.querySelectorAll("[data-note]")).toHaveLength(1);
      expect(document.querySelector('[data-section="notes"]')).toBeNull();
    });

    it("lists a note whose source has no row under Notes at the end, never dropping it", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ notes: [note("rds-events", [NETWORK])] }));
      page();
      await screen.findByText("Function URL auth");
      const notes = document.querySelector('[data-section="notes"]') as HTMLElement;
      expect(notes.querySelector("h2")?.textContent).toBe("Notes");
      expect(notes.querySelector("h2 svg")).toBeNull();
      const item = notes.querySelector('[data-loose-note="rds-events"]') as HTMLElement;
      expect(item.textContent).toContain("Database events");
      expect(item.textContent).toContain("Judgement kept from 2026-11-22 08:00 UTC: database inventory not current.network");
      expect(document.body.textContent).not.toMatch(/[·•∙]/);
      quiet(item.querySelector("[data-note]") as HTMLElement);
      // It comes last on the page.
      const sections = [...document.querySelectorAll("[data-section]")];
      expect(sections[sections.length - 1]).toBe(notes);
    });

    it("looks as today with no notes, absent or empty", async () => {
      for (const view of [coverageView(), coverageView({ notes: [] })]) {
        vi.mocked(api.awsCoverage).mockResolvedValue(view);
        const { unmount } = page();
        await screen.findByText("Function URL auth");
        expect(document.querySelector("[data-note]")).toBeNull();
        expect(document.querySelector('[data-section="notes"]')).toBeNull();
        unmount();
      }
    });

    it("never turns notes into a warning: a page with only notes reads every source as read", async () => {
      vi.mocked(api.awsCoverage).mockResolvedValue(
        coverageView({
          summary: { accounts_read: 4, accounts_total: 4, not_read: 0, capped: 0, off_in_aws: 0 },
          not_read: [],
          capped: [],
          off_in_aws: [],
          notes: [note("rds-events", [PROD]), note("lambda", [DATA], "changes_not_read")],
        }),
      );
      page();
      await screen.findByText("Every source was read");
      expect(document.querySelector("[data-warning-line]")).toBeNull();
      expect(document.querySelector('[data-section="not-read"]')).toBeNull();
      expect(document.querySelector('[data-number="not_read"]')?.textContent).toContain("0");
      expect(document.querySelectorAll("[data-loose-note]")).toHaveLength(2);
      for (const line of document.querySelectorAll("[data-note]")) quiet(line);
    });
  });

  describe("Off in AWS by Region", () => {
    const REGIONS = [
      "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-southeast-1", "ap-southeast-2",
      "ap-southeast-5", "ca-central-1", "eu-central-1", "eu-north-1", "eu-west-1", "eu-west-2", "eu-west-3",
      "sa-east-1", "us-east-1", "us-east-2", "us-west-1", "us-west-2",
    ];
    const ON = ["ap-southeast-1", "ap-southeast-5"];
    const offRow = (over: Partial<CoverageRow>): CoverageRow => ({
      source: "guardduty", outcome: "off_in_aws", reason: "not_enabled", accounts: [NETWORK, PROD], cant_run: "threat findings", ...over,
    });
    const show = async (row: CoverageRow) => {
      vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ off_in_aws: [row] }));
      page();
      await screen.findByText("Function URL auth");
      return document.querySelector('[data-section="off-in-aws"] [data-row="guardduty"]') as HTMLElement;
    };

    it("says off in every Region when it is on in none", async () => {
      const row = await show(offRow({ off_in: REGIONS, on_in: [], regions: 18 }));
      expect(row.querySelector("[data-regions]")?.textContent).toBe("Off in all 18 Regions");
      expect(row.querySelector("[data-line]")?.textContent).toBe("network and prod");
    });

    it("counts the Regions it is off in and names those it is on in, never off for the whole account", async () => {
      const row = await show(offRow({ off_in: REGIONS.filter((r) => !ON.includes(r)), on_in: ON, regions: 18 }));
      const line = row.querySelector("[data-regions]") as HTMLElement;
      expect(line.textContent).toBe("Off in 16 of 18 Regions, on in ap-southeast-1, ap-southeast-5");
      expect(document.body.textContent).not.toMatch(/[·•∙]/);
      expect(line.textContent).not.toMatch(/Off in all/);
      // Each Region name stays whole on a narrow screen.
      const names = [...line.querySelectorAll("[data-region]")];
      expect(names.map((n) => n.textContent)).toEqual(ON);
      for (const n of names) expect(n.className).toContain("whitespace-nowrap");
      expect(line.querySelector("[data-regions-toggle]")).toBeNull();
    });

    it("folds a long list of Regions it is on in, and opens it on request", async () => {
      const on = REGIONS.slice(0, 15);
      const row = await show(offRow({ off_in: REGIONS.slice(15), on_in: on, regions: 18 }));
      const line = row.querySelector("[data-regions]") as HTMLElement;
      expect(line.textContent).toBe("Off in 3 of 18 Regions, on in ap-northeast-1, ap-northeast-2, ap-northeast-3 +12 more");
      const toggle = within(line).getByRole("button", { name: "+12 more" });
      expect(toggle.getAttribute("aria-expanded")).toBe("false");
      fireEvent.click(toggle);
      expect(line.querySelectorAll("[data-region]")).toHaveLength(15);
      expect(toggle.getAttribute("aria-expanded")).toBe("true");
      fireEvent.click(within(line).getByRole("button", { name: "Show fewer" }));
      expect(line.querySelectorAll("[data-region]")).toHaveLength(3);
    });

    it("reads the Region count alone when the server sends no Region names", async () => {
      const row = await show(offRow({ regions: 18 }));
      expect(row.querySelector("[data-regions]")?.textContent).toBe("Off in all 18 Regions");
      expect(row.querySelector("[data-region]")).toBeNull();
    });

    it("keeps the account-only wording from a server that sends no Region detail", async () => {
      const row = await show(offRow({}));
      expect(offRegions(offRow({}))).toBeNull();
      expect(row.querySelector("[data-regions]")).toBeNull();
      expect(row.querySelector("[data-line]")?.textContent).toBe("network and prod");
      expect(row.textContent).not.toContain("Region");
    });
  });

  describe("Slower reads", () => {
    const quiet = (account: string, region: string): SlowedRead => ({
      account, region, interval_seconds: 86400, changes_seconds: 1200, why: "quiet_region",
    });
    const target = (account: string, service: string, seconds: number): SlowedRead => ({
      account, service, interval_seconds: seconds, why: "daily_target",
    });
    const show = async (slowed_reads?: SlowedRead[]) => {
      vi.mocked(api.awsCoverage).mockResolvedValue(coverageView(slowed_reads ? { slowed_reads } : {}));
      page();
      await screen.findByText("Function URL auth");
      return document.querySelector('[data-section="slowed"]') as HTMLElement | null;
    };
    const lines = (section: HTMLElement, account: string) =>
      [...section.querySelectorAll(`[data-slowed-account="${account}"] [data-slowed-line]`)].map((l) => l.textContent);

    it("names quiet Regions with how often they are read and polled", async () => {
      const section = await show([quiet(PROD, "eu-west-3"), quiet(PROD, "sa-east-1")]);
      expect(section).not.toBeNull();
      expect(within(section as HTMLElement).getByRole("button", { name: /Slower reads \(1\)/ }).getAttribute("aria-expanded")).toBe("true");
      expect(section?.querySelector('[data-slowed-account] p')?.textContent).toBe("prod");
      expect(lines(section as HTMLElement, PROD)).toEqual(["eu-west-3, sa-east-1: quiet, read every 24 h, change poll every 20 min"]);
      const regions = [...(section as HTMLElement).querySelectorAll("[data-region]")];
      expect(regions.map((r) => r.textContent)).toEqual(["eu-west-3", "sa-east-1"]);
      for (const r of regions) expect(r.className).toContain("whitespace-nowrap");
    });

    it("says which read the daily call target slowed", async () => {
      const section = await show([target(DATA, "inventory", 21600)]);
      expect(lines(section as HTMLElement, DATA)).toEqual(["Inventory slowed to every 6 h to stay within the daily call target"]);
      expect(section?.querySelector("[data-region]")).toBeNull();
    });

    it("names the daily call budget once per state: one line for the reads it holds back, one per slower pace", async () => {
      const budget = (service: string, seconds: number, region?: string): SlowedRead => ({
        account: DATA, service, region, interval_seconds: seconds, why: "daily_call_budget",
      });
      const section = await show([
        budget("elbv2", 1200),
        budget("api-gateway-auth", 0),
        budget("health-reads", 3600, "eu-west-1"),
        budget("inventory", 0),
        budget("change-rereads", 0),
        budget("lambda-urls", 0),
      ]);
      const shown = lines(section as HTMLElement, DATA);
      expect(shown).toEqual([
        "Slowed to every 20 min by the daily call budget: load balancers",
        "Waiting for the daily call budget: API authorization, inventory, re-reads after changes, function URLs",
        "Slowed to every 1 h by the daily call budget: health reads in eu-west-1",
      ]);
      // No line repeats the budget after a colon, and none carries two colons.
      for (const l of shown) {
        expect(l).not.toContain(": daily call budget reached");
        expect(l?.split(":")).toHaveLength(2);
      }
      expect(section?.querySelectorAll("[data-region]")).toHaveLength(0);
    });

    it("links an account the daily call budget holds to the calls-per-day setting, once", async () => {
      const budget = (service: string, seconds: number): SlowedRead => ({ account: DATA, service, interval_seconds: seconds, why: "daily_call_budget" });
      const section = (await show([budget("inventory", 0), budget("policies", 3600), quiet(PROD, "eu-west-3")])) as HTMLElement;
      const data = section.querySelector(`[data-slowed-account="${DATA}"]`) as HTMLElement;
      expect(data.querySelectorAll("[data-raise-calls]")).toHaveLength(1);
      expect(within(data).getByRole("link", { name: "Raise calls per day for data" }).getAttribute("href")).toBe("/aws/settings#calls-per-day");
      expect(section.querySelector(`[data-slowed-account="${PROD}"] [data-raise-calls]`)).toBeNull();
    });

    it("shows no calls-per-day link for reads the daily target slowed", async () => {
      const section = (await show([target(DATA, "inventory", 21600)])) as HTMLElement;
      expect(section.querySelector("[data-raise-calls]")).toBeNull();
    });

    it("folds a long quiet-Region list to three names and +N more, and marks each line apart", async () => {
      const sixteen = ["us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "eu-west-1", "eu-west-2", "eu-west-3",
        "eu-central-1", "eu-north-1", "eu-south-2", "ap-south-1", "ap-northeast-1", "ap-northeast-2", "ap-southeast-2", "sa-east-1"];
      const section = (await show(sixteen.map((r) => quiet(PROD, r)))) as HTMLElement;
      const line = section.querySelector("[data-slowed-line]") as HTMLElement;
      const toggle = within(line).getByRole("button", { name: "+13 more" });
      expect(toggle.getAttribute("aria-expanded")).toBe("false");
      expect([...line.querySelectorAll("[data-region]")].map((r) => r.textContent)).toEqual(["us-east-1", "us-east-2", "us-west-1"]);
      expect(line.textContent).toBe("us-east-1, us-east-2, us-west-1 +13 more: quiet, read every 24 h, change poll every 20 min");
      fireEvent.click(toggle);
      expect(toggle.textContent).toBe("Show fewer");
      expect(toggle.getAttribute("aria-expanded")).toBe("true");
      expect(line.querySelectorAll("[data-region]")).toHaveLength(16);
      fireEvent.click(toggle);
      expect(line.querySelectorAll("[data-region]")).toHaveLength(3);
      // Each line carries a list marker and a gap from the next, so wrapped lines stay apart.
      const list = line.parentElement as HTMLElement;
      expect(list.className).toContain("list-disc");
      expect(list.className).toContain("space-y-1");
    });

    it("groups both kinds by account, folded when the list is long", async () => {
      const section = (await show([
        quiet(PROD, "eu-west-3"),
        target(PROD, "policies", 43200),
        { ...quiet(NETWORK, "ap-south-1"), interval_seconds: 43200, changes_seconds: 600 },
        target(NETWORK, "inventory", 7200),
        target(DATA, "findings", 5400),
      ])) as HTMLElement;
      const toggle = within(section).getByRole("button", { name: /Slower reads \(5\)/ });
      expect(toggle.getAttribute("aria-expanded")).toBe("false");
      expect(section.querySelector("[data-slowed-line]")).toBeNull();
      fireEvent.click(toggle);
      expect([...section.querySelectorAll("[data-slowed-account]")].map((a) => a.getAttribute("data-slowed-account"))).toEqual([PROD, NETWORK, DATA]);
      expect(lines(section, PROD)).toEqual([
        "eu-west-3: quiet, read every 24 h, change poll every 20 min",
        "Policies slowed to every 12 h to stay within the daily call target",
      ]);
      expect(lines(section, NETWORK)).toEqual([
        "ap-south-1: quiet, read every 12 h, change poll every 10 min",
        "Inventory slowed to every 2 h to stay within the daily call target",
      ]);
      expect(lines(section, DATA)).toEqual(["Findings slowed to every 1 h 30 min to stay within the daily call target"]);
    });

    it("shows no section from a server that does not send slowed reads, or when none are slowed", async () => {
      // The same page with one slowed read shows the section, so its absence below is the field's doing.
      expect(await show([quiet(PROD, "eu-west-3")])).not.toBeNull();
      cleanup();
      expect(await show()).toBeNull();
      expect(screen.queryByText(/Slower reads/)).toBeNull();
      cleanup();
      expect(await show([])).toBeNull();
    });
  });
});
