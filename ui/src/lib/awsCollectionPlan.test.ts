import { describe, expect, it } from "vitest";
import { costPlanFor, costPlanProjected, costPlanReason, costPlanSlowdowns, type CollectionCostView } from "./awsEstate";

// The read plan words on the collection cost card: which reads run slower
// and by how much, why, and the projected day while an account is new.

describe("collection cost read plan words", () => {
  it("names each slowed read with its factor and nothing at normal speed", () => {
    expect(costPlanSlowdowns({ quiet: 4, healthy_target_groups: 2, rotation: 1, inventory: 8 })).toEqual([
      "quiet reads ×4",
      "healthy target groups ×2",
      "inventory ×8",
    ]);
    expect(costPlanSlowdowns({ quiet: 1, healthy_target_groups: 1, rotation: 1, inventory: 1 })).toEqual([]);
  });

  it("shows nothing for a missing plan or missing factors", () => {
    expect(costPlanSlowdowns(undefined)).toEqual([]);
    expect(costPlanSlowdowns(null)).toEqual([]);
    expect(costPlanSlowdowns({})).toEqual([]);
    expect(costPlanSlowdowns({ rotation: 2 })).toEqual(["rotation ×2"]);
  });

  it("maps every known reason and drops an unknown one", () => {
    expect(costPlanReason("within_target")).toBe("Within the daily target");
    expect(costPlanReason("daily_target")).toBe("Slowed to fit the daily target");
    expect(costPlanReason("held")).toBe("Kept slowed until well under the target");
    expect(costPlanReason("over_target")).toBe("Over the target at the most slowed plan");
    expect(costPlanReason("ledger_over_target")).toBe("Last 24 hours over the target");
    expect(costPlanReason("measuring")).toBe("Measuring reads");
    expect(costPlanReason("something_new")).toBeNull();
    expect(costPlanReason("toString")).toBeNull();
    expect(costPlanReason("")).toBeNull();
    expect(costPlanReason(undefined)).toBeNull();
  });

  it("shows the projected day only in an account's first day", () => {
    expect(costPlanProjected({ account: "a", first_day: true, projected_calls_per_day: 21500 })).toBe("projected 21,500/day");
    expect(costPlanProjected({ account: "a", first_day: false, projected_calls_per_day: 21500 })).toBeNull();
    expect(costPlanProjected({ account: "a", first_day: true })).toBeNull();
    expect(costPlanProjected(undefined)).toBeNull();
  });

  it("shows no projected day while the reads are measured or when the projection is zero", () => {
    expect(costPlanProjected({ account: "a", first_day: true, reason: "measuring", projected_calls_per_day: 0 })).toBeNull();
    expect(costPlanProjected({ account: "a", first_day: true, reason: "measuring", projected_calls_per_day: 4200 })).toBeNull();
    expect(costPlanProjected({ account: "a", first_day: true, reason: "within_target", projected_calls_per_day: 0 })).toBeNull();
    expect(costPlanProjected({ account: "a", first_day: true, reason: "within_target", projected_calls_per_day: -5 })).toBeNull();
    expect(costPlanProjected({ account: "a", first_day: true, reason: "within_target", projected_calls_per_day: 1 })).toBe("projected 1/day");
  });

  it("finds an account's plan and tolerates a missing or empty list", () => {
    const view: Pick<CollectionCostView, "plans"> = { plans: [{ account: "a", reason: "held" }, { account: "b", reason: "measuring" }] };
    expect(costPlanFor(view, "b")?.reason).toBe("measuring");
    expect(costPlanFor(view, "c")).toBeUndefined();
    expect(costPlanFor({}, "a")).toBeUndefined();
    expect(costPlanFor({ plans: null }, "a")).toBeUndefined();
    expect(costPlanFor({ plans: [] }, "a")).toBeUndefined();
  });
});
