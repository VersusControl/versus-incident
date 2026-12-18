import { describe, expect, it } from "vitest";
import type { FinOpsBridgeRow } from "@/lib/api";
import { entriesThatFit, packBlocks, shortRowLabel, splitRowNote } from "./reportRows";

const row = (label: string, resource_id?: string): FinOpsBridgeRow => ({ id: "r", cause: "usage_up", label, amount_micros: 1, resource_id });

describe("shortRowLabel", () => {
  it("drops the resource the label names after the subject", () => {
    expect(shortRowLabel(row("Used more: network traffic (NAT) through nat-0a1b2c3d", "nat-0a1b2c3d"))).toBe("Used more: network traffic (NAT)");
  });

  it("drops the detailed-depth resource form", () => {
    expect(shortRowLabel(row("Used more: NAT Gateway / nat-1a", "nat-1a"))).toBe("Used more: NAT Gateway");
  });

  it("keeps the first-cost date of a new resource", () => {
    expect(shortRowLabel(row("New usage: databases through db-1 (from Dec 3)", "db-1"))).toBe("New usage: databases (from Dec 3)");
  });

  it("keeps a label that names no resource, or names it elsewhere", () => {
    expect(shortRowLabel(row("Used more: databases"))).toBe("Used more: databases");
    expect(shortRowLabel(row("Network traffic", "nat-1a"))).toBe("Network traffic");
    expect(shortRowLabel(row("Used more: nat-1a traffic through gw", "nat-1a"))).toBe("Used more: nat-1a traffic through gw");
  });
});

describe("splitRowNote", () => {
  it("splits the row note off the end of the sentence", () => {
    expect(splitRowNote("Object storage went up $126 this month. This row: $90 against the same days of November, from a higher unit price.")).toEqual({
      text: "Object storage went up $126 this month.",
      note: "This row: $90 against the same days of November, from a higher unit price.",
    });
  });

  it("keeps a sentence with no note whole", () => {
    expect(splitRowNote("Databases went up $112 this month.")).toEqual({ text: "Databases went up $112 this month." });
  });

  it("reads a note that stands alone", () => {
    expect(splitRowNote("This row: down $300 against September.")).toEqual({ text: "", note: "This row: down $300 against September." });
  });
});

describe("entriesThatFit", () => {
  it("counts the entries that end inside the limit, never skipping one", () => {
    expect(entriesThatFit([100, 200, 300], 250)).toBe(2);
    expect(entriesThatFit([100, 400, 200], 250)).toBe(1);
    expect(entriesThatFit([], 250)).toBe(0);
    expect(entriesThatFit([0, 0, 0], 250)).toBe(3);
  });
});

describe("packBlocks", () => {
  it("fills each sheet in order and starts the next where a block would run past the limit", () => {
    // Blocks of 300px from 100px down: two fit under 800, the third starts sheet 2 at the same top.
    const tops = [100, 400, 700, 1000, 1300];
    const bottoms = [400, 700, 1000, 1300, 1600];
    expect(packBlocks(tops, bottoms, 800)).toEqual([0, 0, 1, 1, 2]);
  });

  it("gives a block taller than a sheet a sheet of its own, never splitting or dropping it", () => {
    expect(packBlocks([100, 200, 1300], [200, 1300, 1400], 800)).toEqual([0, 1, 2]);
  });

  it("keeps everything on one sheet when it fits, and reads no blocks as none", () => {
    expect(packBlocks([0, 0, 0], [0, 0, 0], 800)).toEqual([0, 0, 0]);
    expect(packBlocks([], [], 800)).toEqual([]);
  });
});
