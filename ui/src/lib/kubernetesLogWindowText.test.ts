import { describe, expect, it } from "vitest";
import { logWindowCaptionSize, logWindowText } from "./kubernetesLogWindowText";

const broke = Date.parse("2026-10-14T12:04:00Z");
const text = (from: number, to: number) => logWindowText(broke + from * 1000, broke + to * 1000, broke);

describe("Log window caption", () => {
  it.each([
    [-270, 360, "Logs from 4 min 30 s before to 6 min after the break"],
    [-300, 0, "Logs from the 5 min before the break"],
    [0, 120, "Logs from the 2 min after the break"],
    [-600, -330, "Logs from 10 min to 5 min 30 s before the break"],
    [45, 180, "Logs from 45 s to 3 min after the break"],
    [-3900, 3600, "Logs from 1 h 5 min before to 1 h after the break"],
  ])("tells a window of %i to %i seconds from the break in words", (from, to, expected) => {
    expect(text(from, to)).toBe(expected);
    expect(text(from, to)).not.toMatch(/[·•]|\.\.\.|[+-]\d/);
  });

  it("takes one line on a wide chart and grows in height where the chart is narrow", () => {
    const caption = text(-270, 360);
    expect(logWindowCaptionSize(caption).height).toBe(22);
    const phone = logWindowCaptionSize(caption, 226), narrow = logWindowCaptionSize(caption, 120);
    expect(phone.width).toBe(220);
    expect(narrow.width).toBe(120);
    expect(narrow.height).toBeGreaterThan(phone.height);
  });
});
