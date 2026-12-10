import { describe, expect, it } from "vitest";
import { monoValue, onOff, sentenceLabel, yesNo } from "@/lib/settingsValues";

describe("settings value wording", () => {
  it.each([
    ["Bot Token", "Bot token"],
    ["SMTP Host", "SMTP host"],
    ["Channel ID", "Channel ID"],
    ["API Type", "API type"],
    ["Other URL Keys", "Other URL keys"],
    ["Power Automate URL", "Power Automate URL"],
    ["To", "To"],
  ])("%s reads as %s", (label, want) => {
    expect(sentenceLabel(label)).toBe(want);
  });

  it("shows yes/no as On/Off", () => {
    expect(onOff(true)).toBe("On");
    expect(onOff(false)).toBe("Off");
  });

  it("sets identifiers in mono and words and numbers in the body font", () => {
    expect(monoValue("smtp.example.com")).toBe(true);
    expect(monoValue("primary")).toBe(true);
    expect(monoValue("587")).toBe(false);
    expect(monoValue("Acknowledge")).toBe(false);
    expect(monoValue("Versus incident alert")).toBe(false);
  });

  it("reads booleans and the true/false strings as yes/no, nothing else", () => {
    expect(yesNo(true)).toBe(true);
    expect(yesNo("true")).toBe(true);
    expect(yesNo(false)).toBe(false);
    expect(yesNo("false")).toBe(false);
    expect(yesNo("False")).toBeNull();
    expect(yesNo("primary")).toBeNull();
    expect(yesNo(0)).toBeNull();
  });
});
