// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import type { CostBudget, CostBudgetAccount } from "@/lib/awsEstate";
import { CollectionCostCard } from "./CollectionCostCard";
import { renderAwsPage } from "./shared/renderAwsPage";
import { awsAccount } from "./awsFixtures";
import { costView, coverageView, NETWORK, PLATFORM, PROD } from "./shared/estateFixtures";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsCollectionCost: vi.fn(), awsCoverage: vi.fn() } };
});

beforeEach(() => {
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const accounts = [
  awsAccount({ account_id: NETWORK, display_name: "network" }),
  awsAccount({ account_id: PROD, display_name: "prod" }),
  awsAccount({ account_id: PLATFORM, display_name: "platform" }),
];
const card = () => renderAwsPage(<CollectionCostCard accounts={accounts} />, "/aws/settings");

describe("Collection cost card", () => {
  it("shows the calls, the month's estimate, capped sources and stretched accounts", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
    card();
    await screen.findByText("Calls 24 h");
    const n = (k: string) => document.querySelector(`[data-number="${k}"] dd`)?.textContent;
    expect(n("Calls 24 h")).toBe("62,840");
    expect(n("Estimate a month")).toBe("~$46");
    expect(n("Sources capped")).toBe("1");
    expect(n("Stretched")).toBe("1");
    expect(document.querySelector('[data-estimate="trail"]')?.textContent).toContain("(1 found)");
  });

  it("lists calls by account name and source, with a total", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
    card();
    await screen.findByText("Calls by source");
    const row = document.querySelector(`[data-account="${NETWORK}"]`) as HTMLElement;
    expect(row.textContent).toContain("network");
    expect(row.textContent).toContain("10,260");
    // No account called the credential report: no column.
    expect(document.querySelector("[data-by-source] thead")?.textContent).not.toContain("Credential report");
  });

  it("takes the stretched accounts from the server", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...costView(), stretched_accounts: 3 });
    card();
    await screen.findByText("Calls 24 h");
    expect(document.querySelector('[data-number="Stretched"] dd')?.textContent).toBe("3");
  });

  it("names what a reached budget left unread, from its Capped coverage row", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
    card();
    const line = await waitFor(() => {
      const el = document.querySelector('[data-budget="findings"] [data-reached-line]');
      if (!el) throw new Error("not yet");
      return el;
    });
    expect(line.textContent).toBe("Inspector in platform: 3,000+ read, known exploited ones first");
  });

  it("marks only the budget that was reached", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
    card();
    await screen.findByText("Budget per cycle");
    expect(document.querySelector('[data-budget="findings"]')?.getAttribute("data-reached")).toBe("true");
    expect(document.querySelector('[data-budget="findings"]')?.textContent).toContain("50 of 50 pages");
    expect(document.querySelector('[data-budget="health"]')?.getAttribute("data-reached")).toBeNull();
  });

  it("gives the calls-a-day budget the anchor the calls-per-day links land on", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
    card();
    await screen.findByText("Budget per cycle");
    expect(document.getElementById("calls-per-day")?.getAttribute("data-budget")).toBe("calls_per_day");
    expect(document.querySelectorAll("#calls-per-day")).toHaveLength(1);
  });

  describe("calls a day", () => {
    const UNNAMED = "804756348593";
    const acct = (account: string, used: number, budget?: string, not_counted = 0): CostBudgetAccount => ({
      account, limit: 1000, used, not_counted, reached: budget !== undefined, budget,
    });
    const withCalls = (accts: CostBudgetAccount[], not_counted = 0) => {
      const nearest = accts.reduce((m, a) => (a.used / a.limit > m.used / m.limit ? a : m), accts[0]);
      const calls: CostBudget = {
        source: "calls_per_day", limit: 1000, used: nearest.used, unit: "calls", reached: nearest.reached, coverage_sources: [], not_counted, accounts: accts,
      };
      return costView({ budgets: [calls, ...costView().budgets.filter((b) => b.source !== "calls_per_day")] });
    };
    const row = async () => {
      await screen.findByText("Budget per cycle");
      return document.getElementById("calls-per-day") as HTMLElement;
    };

    it("one account: one row against its own target, no warning while under it", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(UNNAMED, 177)]));
      card();
      const r = await row();
      expect(r.getAttribute("data-budget")).toBe("calls_per_day");
      expect(r.textContent).toBe("Calls a day177 of 1,000");
      expect(r.getAttribute("data-reached")).toBeNull();
      expect(within(r).queryByLabelText("Budget reached")).toBeNull();
      expect(r.querySelector("[data-calls-account]")).toBeNull();
    });

    it("two accounts: a row each, by name or ID, each against its own target and never summed", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(PROD, 640), acct(UNNAMED, 177)]));
      card();
      const r = await row();
      const rows = [...r.querySelectorAll<HTMLElement>("[data-calls-account]")];
      expect(rows.map((a) => a.textContent)).toEqual(["prod640 of 1,000", `${UNNAMED}177 of 1,000`]);
      expect(r.textContent).not.toContain("817");
      expect(r.textContent).not.toContain("2,000");
      expect(document.querySelectorAll("#calls-per-day")).toHaveLength(1);
    });

    it.each([
      ["daily_call_budget", false],
      ["daily_call_budget_floors", true],
    ])("reached with %s: marks the account, and says when the target is below the floor reads", async (code, floors) => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(PROD, 1000, code), acct(NETWORK, 300)]));
      card();
      const r = await row();
      expect(r.getAttribute("data-reached")).toBe("true");
      const prod = r.querySelector(`[data-calls-account="${PROD}"]`) as HTMLElement;
      const network = r.querySelector(`[data-calls-account="${NETWORK}"]`) as HTMLElement;
      expect(within(prod).getByLabelText("Budget reached")).toBeTruthy();
      expect(within(network).queryByLabelText("Budget reached")).toBeNull();
      expect(prod.querySelector("[data-floors-note]")?.textContent ?? null).toBe(floors ? "Too low for health and change-feed reads" : null);
      expect(r.querySelectorAll("[data-floors-note]")).toHaveLength(floors ? 1 : 0);
    });

    // The last column: the budget's own `limits` is on because another account, nearest its target, is slowed.
    it.each([
      ["limits only", { limits: true, reached: false }, true, false, false],
      ["reached", { limits: true, reached: true, budget: "daily_call_budget" }, false, true, false],
      ["neither", { limits: false, reached: false }, false, false, false],
      ["an older server without limits", { reached: false }, false, false, false],
      ["off for this account while the budget's own limits is on", { limits: false, reached: false }, false, false, true],
    ] as const)("slowing reads, %s: a quiet line only while slowed and not reached", async (_, state, note, warn, nearestSlowed) => {
      const slowed: CostBudgetAccount = { ...acct(PROD, 900), ...state };
      const other: CostBudgetAccount = nearestSlowed ? { ...acct(NETWORK, 950), limits: true } : acct(NETWORK, 300);
      const view = withCalls([slowed, other]);
      if (nearestSlowed) view.budgets[0].limits = true;
      vi.mocked(api.awsCollectionCost).mockResolvedValue(view);
      card();
      const r = await row();
      const prod = r.querySelector(`[data-calls-account="${PROD}"]`) as HTMLElement;
      expect(prod.querySelector("[data-limits-note]")?.textContent ?? null).toBe(note ? "Slowing reads to stay under it" : null);
      expect(within(prod).queryByLabelText("Budget reached") !== null).toBe(warn);
      // Each account reads its own flag: the nearest account's line never spreads to the others.
      const network = r.querySelector(`[data-calls-account="${NETWORK}"]`) as HTMLElement;
      expect(network.querySelector("[data-limits-note]")?.textContent ?? null).toBe(nearestSlowed ? "Slowing reads to stay under it" : null);
      expect(r.querySelectorAll("[data-limits-note]")).toHaveLength((note ? 1 : 0) + (nearestSlowed ? 1 : 0));
      cleanup();
      // One account: the same line on the single row.
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([slowed]));
      card();
      const single = await row();
      expect(single.querySelector("[data-limits-note]")?.textContent ?? null).toBe(note ? "Slowing reads to stay under it" : null);
      expect(within(single).queryByLabelText("Budget reached") !== null).toBe(warn);
    });

    it("one account over its floors: the warning and the floors note on the single row", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(UNNAMED, 1000, "daily_call_budget_floors")]));
      card();
      const r = await row();
      expect(within(r).getByLabelText("Budget reached")).toBeTruthy();
      expect(r.querySelector("[data-floors-note]")?.textContent).toBe("Too low for health and change-feed reads");
    });

    it("several accounts: each account's first-read calls under that account, never their total", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(PROD, 4, "daily_call_budget_floors", 198), acct(UNNAMED, 3, "daily_call_budget_floors", 108), acct(NETWORK, 2)], 306));
      card();
      const r = await row();
      const note = (account: string) => r.querySelector(`[data-calls-account="${account}"] [data-not-counted]`)?.textContent ?? null;
      expect(note(PROD)).toBe("First read: 198 calls, not counted");
      expect(note(UNNAMED)).toBe("First read: 108 calls, not counted");
      expect(note(NETWORK)).toBeNull();
      expect(r.querySelectorAll("[data-not-counted]")).toHaveLength(2);
      expect(r.textContent).not.toContain("306");
    });

    it("gives every cycle budget row a stable id a link can land on", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(costView());
      card();
      await screen.findByText("Budget per cycle");
      for (const source of ["health", "inventory", "findings"]) {
        expect(document.getElementById(`budget-${source}`)?.getAttribute("data-budget")).toBe(source);
      }
      expect(document.getElementById("calls-per-day")?.getAttribute("data-budget")).toBe("calls_per_day");
    });

    it("notes the first read's calls the cap leaves out, once, and only when there are some", async () => {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(UNNAMED, 177, "daily_call_budget_floors", 1361)], 1361));
      card();
      const r = await row();
      expect([...r.querySelectorAll("[data-not-counted]")].map((n) => n.textContent)).toEqual(["First read: 1,361 calls, not counted"]);
      cleanup();
      vi.mocked(api.awsCollectionCost).mockResolvedValue(withCalls([acct(UNNAMED, 177)]));
      card();
      expect((await row()).querySelector("[data-not-counted]")).toBeNull();
    });
  });

  it("says an unknown multiplier is not known, never $0", async () => {
    const v = costView();
    vi.mocked(api.awsCollectionCost).mockResolvedValue({
      ...v,
      estimate_month: { ...v.estimate_month, guardduty_usd: null, extra_trail_copies_usd: null, extra_trail_copies: null },
    });
    card();
    await screen.findByText("Calls 24 h");
    expect(document.querySelector('[data-estimate="guardduty"]')?.textContent).toContain("not known");
    expect(document.querySelector('[data-estimate="trail"]')?.textContent).toContain("not read");
  });

  it("stays off the page when the connector is off", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...costView(), enabled: false });
    card();
    // The loading card shows first; the answer removes the card entirely.
    await waitFor(() => expect(document.querySelector("[data-collection-cost]")).toBeNull());
    expect(api.awsCollectionCost).toHaveBeenCalled();
  });

  it("stays off the page when the server has no cost read", async () => {
    vi.mocked(api.awsCollectionCost).mockRejectedValue(new ApiError(404, "not found"));
    card();
    await waitFor(() => expect(document.querySelector("[data-collection-cost]")).toBeNull());
  });

  it("reads a lower-bound estimate as $N+, spoken as at least $N", async () => {
    const v = costView();
    vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...v, estimate_month: { ...v.estimate_month, extra_trail_copies_usd: null } });
    card();
    await screen.findByText("Calls 24 h");
    const dd = document.querySelector('[data-number="Estimate a month"] dd') as HTMLElement;
    expect(dd.querySelector('[aria-hidden="true"]')?.textContent).toBe("$7.70+");
    expect(dd.querySelector(".sr-only")?.textContent).toBe("at least $7.70");
    expect(dd.querySelector('[aria-hidden="true"]')?.textContent).not.toMatch(/at least|more than|not all read/);
    expect(document.querySelector('[data-number="Estimate a month"] dd')?.textContent).not.toContain("~");
  });

  it("leaves out the second-trail line when no second trail was found", async () => {
    const v = costView();
    vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...v, estimate_month: { ...v.estimate_month, extra_trail_copies: 0, extra_trail_copies_usd: 0 } });
    card();
    await screen.findByText("Calls 24 h");
    expect(document.querySelector('[data-estimate="trail"]')).toBeNull();
    expect(document.querySelector('[data-number="Estimate a month"] dd')?.textContent).toBe("~$7.70");
  });

  it("leaves out the second-trail line when none was found, even with some accounts' trails not read", async () => {
    const v = costView();
    vi.mocked(api.awsCollectionCost).mockResolvedValue({ ...v, estimate_month: { ...v.estimate_month, extra_trail_copies: 0, extra_trail_copies_usd: 0, unknown_accounts: [PROD] } });
    card();
    await screen.findByText("Calls 24 h");
    expect(document.querySelector('[data-estimate="trail"]')).toBeNull();
    expect(document.querySelector("[data-collection-cost]")?.textContent).not.toContain("$0.00");
    // The unread trails still make the headline a lower bound.
    expect(document.querySelector('[data-number="Estimate a month"] dd [aria-hidden="true"]')?.textContent).toBe("$7.70+");
  });

  it("names each read under its budget source with its calls per account", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue({
      ...costView(),
      reads: [
        { account: PROD, read: "certificates", source: "inventory", calls: 120 },
        { account: NETWORK, read: "certificates", source: "inventory", calls: 1200 },
        // As the server sends them: every named read counts under Inventory.
        { account: PROD, read: "rds_events", source: "inventory", calls: 0 },
        { account: PROD, read: "eks_insights", source: "inventory", calls: 14 },
        { account: PROD, read: "service_quotas", source: "inventory", calls: 6 },
        { account: PROD, read: "support_dates", source: "inventory", calls: 2 },
      ],
    });
    card();
    await screen.findByText("Calls by read");
    const sources = [...document.querySelectorAll("[data-read-source]")].map((e) => e.getAttribute("data-read-source"));
    expect(sources).toEqual(["inventory"]);
    const inventory = document.querySelector('[data-read-source="inventory"]') as HTMLElement;
    expect(inventory.querySelector("h4")?.textContent).toBe("Inventory");
    const line = (key: string) => document.querySelector(`[data-read="${key}"]`) as HTMLElement;
    expect(line("certificates").textContent).toBe("Certificatesprod 120network 1,200");
    expect(line("rds_events").closest("[data-read-source]")?.getAttribute("data-read-source")).toBe("inventory");
    expect(line("eks_insights").textContent).toContain("EKS cluster insights");
    expect(line("service_quotas").textContent).toContain("Service quotas");
    expect(line("support_dates").textContent).toContain("End-of-support dates");
    // A known zero is a number, not a gap.
    expect(line("rds_events").textContent).toBe("Database eventsprod 0");
  });

  it("renders as before with no reads, or an empty list", async () => {
    for (const view of [costView(), { ...costView(), reads: [] }]) {
      vi.mocked(api.awsCollectionCost).mockResolvedValue(view);
      const { unmount } = card();
      await screen.findByText("Calls by source");
      expect(document.querySelector("[data-named-reads]")).toBeNull();
      expect(screen.queryByText("Calls by read")).toBeNull();
      unmount();
    }
  });

  it("names a read and a source it does not know in plain words", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue({
      ...costView(),
      reads: [
        { account: "999988887777", read: "lambda_layers", source: "new_budget", calls: 3 },
        { account: PROD, read: "", source: "inventory", calls: 1 },
      ],
    });
    card();
    await screen.findByText("Calls by read");
    const unknown = document.querySelector('[data-read="lambda_layers"]') as HTMLElement;
    expect(unknown.textContent).toBe("Lambda layers999988887777 3");
    expect(document.querySelector('[data-read-source="new_budget"] h4')?.textContent).toBe("New budget");
    expect(document.querySelector('[data-read=""]')?.textContent).toContain("Other read");
    // Known sources come first.
    expect(document.querySelector("[data-read-source]")?.getAttribute("data-read-source")).toBe("inventory");
  });
});

describe("Collection cost read plan by account", () => {
  it("shows the projected day, the slowed reads and the reason on the account's row", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(
      costView({
        plans: [
          { account: PROD, first_day: true, projected_calls_per_day: 31200, target: 20000, reason: "daily_target", plan: { quiet: 4, healthy_target_groups: 2, rotation: 1, inventory: 8 } },
          { account: NETWORK, first_day: false, projected_calls_per_day: 9000, target: 20000, reason: "within_target", plan: { quiet: 1, healthy_target_groups: 1, rotation: 1, inventory: 1 } },
          { account: PLATFORM, reason: "a_reason_from_a_newer_server", plan: { quiet: 1, healthy_target_groups: 1, rotation: 1, inventory: 1 } },
        ],
      }),
    );
    card();
    await screen.findByText("Calls by source");
    const prod = document.querySelector(`[data-account="${PROD}"]`) as HTMLElement;
    expect(prod.querySelector("[data-projected]")?.textContent).toBe("projected 31,200/day");
    expect([...prod.querySelectorAll("[data-plan-slowed] [data-plan-item]")].map((el) => el.textContent)).toEqual(["quiet reads ×4", "healthy target groups ×2", "inventory ×8"]);
    expect(prod.querySelector("[data-plan-reason]")?.textContent).toBe("Slowed to fit the daily target");
    const network = document.querySelector(`[data-account="${NETWORK}"]`) as HTMLElement;
    expect(network.querySelector("[data-projected]")).toBeNull();
    expect(network.querySelector("[data-plan-slowed]")).toBeNull();
    expect(network.querySelector("[data-plan-reason]")?.textContent).toBe("Within the daily target");
    const platform = document.querySelector(`[data-account="${PLATFORM}"]`) as HTMLElement;
    expect(platform.querySelector("[data-plan-slowed]")).toBeNull();
    expect(platform.querySelector("[data-plan-reason]")).toBeNull();
  });

  it("keeps each slowed read on one line and wraps only between reads", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(
      costView({ plans: [{ account: PROD, reason: "over_target", plan: { quiet: 4, healthy_target_groups: 2, rotation: 4, inventory: 8 } }] }),
    );
    card();
    await screen.findByText("Calls by source");
    const prod = document.querySelector(`[data-account="${PROD}"]`) as HTMLElement;
    const items = [...prod.querySelectorAll("[data-plan-item]")];
    expect(items.map((el) => el.textContent)).toEqual(["quiet reads ×4", "healthy target groups ×2", "rotation ×4", "inventory ×8"]);
    for (const el of items) expect(el.className).toContain("whitespace-nowrap");
    // The reads are set apart by a gap, never a dot, and wrap only between reads.
    const slowed = prod.querySelector("[data-plan-slowed]") as HTMLElement;
    expect(slowed.className).toContain("flex-wrap");
    expect(slowed.className).toContain("gap-x-3");
    expect(slowed.textContent).not.toMatch(/[·•∙]/);
    expect([...slowed.childNodes].filter((n) => n.nodeType === Node.TEXT_NODE)).toEqual([]);
    // The plan column shows from the small breakpoint up; on a phone the plan sits on its own row under the account.
    const column = (prod.querySelector("[data-plan]") as HTMLElement).classList;
    expect(column.contains("hidden") && column.contains("sm:table-cell")).toBe(true);
    const under = prod.nextElementSibling as HTMLElement;
    expect(under.getAttribute("data-plan-under")).toBe(PROD);
    expect(under.className).toContain("sm:hidden");
    const cell = under.querySelector("td") as HTMLTableCellElement;
    expect(cell.colSpan).toBe(prod.querySelectorAll("td").length - 1);
    expect(cell.textContent).toBe("quiet reads ×4healthy target groups ×2rotation ×4inventory ×8Over the target at the most slowed plan");
  });

  it("shows no projected line while the reads are measured, and keeps the reason", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(
      costView({ plans: [{ account: PROD, first_day: true, projected_calls_per_day: 0, target: 20000, reason: "measuring", plan: { quiet: 1, healthy_target_groups: 1, rotation: 1, inventory: 1 } }] }),
    );
    card();
    await screen.findByText("Calls by source");
    const prod = document.querySelector(`[data-account="${PROD}"]`) as HTMLElement;
    expect(prod.querySelector("[data-projected]")).toBeNull();
    expect(prod.textContent).not.toContain("projected");
    expect(prod.querySelector("[data-plan-reason]")?.textContent).toBe("Measuring reads");
  });

  it("draws the table without a plan column when the server sends no plans", async () => {
    const older = costView();
    expect("plans" in older).toBe(false);
    vi.mocked(api.awsCollectionCost).mockResolvedValue(older);
    card();
    await screen.findByText("Calls by source");
    expect(document.querySelector("[data-by-source] thead")?.textContent).not.toContain("Read plan");
    expect(document.querySelector("[data-plan]")).toBeNull();
    expect(document.querySelector("[data-plan-under]")).toBeNull();
    expect(document.querySelector("[data-projected]")).toBeNull();
    expect((document.querySelector(`[data-account="${NETWORK}"]`) as HTMLElement).textContent).toContain("10,260");
  });

  it("draws the table without a plan column for an empty or null plan list", async () => {
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView({ plans: null }));
    card();
    await screen.findByText("Calls by source");
    expect(document.querySelector("[data-plan]")).toBeNull();
    cleanup();
    vi.mocked(api.awsCollectionCost).mockResolvedValue(costView({ plans: [] }));
    card();
    await screen.findByText("Calls by source");
    expect(document.querySelector("[data-plan]")).toBeNull();
  });
});
