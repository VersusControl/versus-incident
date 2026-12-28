import { describe, expect, it } from "vitest";
import { priorityWords, sentToWords } from "./alertPriority";

const row = (over: Partial<Parameters<typeof priorityWords>[0]> = {}) => ({
  severity: "medium",
  status: "fatigued",
  priority_reason: "score=0.4294 severity=0.5 novelty=0.2 service_tier=0.5",
  ...over,
});

describe("priorityWords", () => {
  it("names what lowered a repeating alert, and both ways to always get it", () => {
    expect(priorityWords(row())).toEqual({
      level: "Low importance",
      reasons: ["Lowered because it keeps repeating."],
      advice: "To always get this alert, click Not spam, or set its severity to high or critical in the tool that sends it.",
    });
  });

  it("says a high or critical alert is always sent", () => {
    const words = priorityWords(row({ severity: "critical", priority_reason: "score=0.9118 floor=page-now severity=1 novelty=1 service_tier=0.5" }));
    expect(words?.level).toBe("High importance, always sent");
    expect(words?.reasons).toEqual([
      "High and critical alerts are always sent.",
      "Raised by its critical severity.",
      "Raised because it is new.",
    ]);
    expect(words?.advice).toContain("lower the severity");
  });

  it("keeps a repeating critical alert at high importance", () => {
    expect(priorityWords(row({ severity: "critical", priority_reason: "score=0.6882 floor=page-now severity=1 novelty=0.05 service_tier=0.5" }))?.level).toBe("High importance, always sent");
  });

  it("says how a severity Versus doesn't rate, or none, counts", () => {
    expect(priorityWords(row({ severity: "warning" }))?.reasons[0]).toBe('The severity "warning" counts as medium.');
    expect(priorityWords(row({ severity: "" }))?.reasons[0]).toBe("It has no severity, so it counts as medium.");
  });

  it("offers only what works for the row", () => {
    expect(priorityWords(row({ status: "tracking" }))?.advice).not.toContain("Not spam");
    expect(priorityWords(row({ detection_occurrence_count: 12 }))?.advice).toBe("To always get this alert, click Not spam.");
    expect(priorityWords(row({ status: "reclaimed" }))?.advice).toBe("You marked it as not spam, so it is always sent.");
    expect(priorityWords(row({ unreachable: true }))?.advice).toBe("");
  });

  it.each([
    undefined,
    "",
    "severity=critical",
    "score=0.4 severity=0.5",
    "score=0.4 severity=0.5 novelty=0.2 mood=0.5",
    "score=0.4 severity=0.5 novelty=NaN",
    "score=0.4 severity=5 novelty=0.2",
    "score=0.4 severity=0.5 novelty=0.2 novelty=0.3",
  ])("shows nothing for a form it doesn't know: %s", (reason) => {
    expect(priorityWords(row({ priority_reason: reason }))).toBeNull();
  });
});

describe("sentToWords", () => {
  it("turns the routing value into words", () => {
    expect(sentToWords("suppressed")).toBe("Not sent");
    expect(sentToWords("custom:slack")).toBe("Slack");
    expect(sentToWords("custom:slack:failed")).toBe("Sending to Slack failed");
    expect(sentToWords("")).toBe("");
  });
});
