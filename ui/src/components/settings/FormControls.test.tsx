// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { Switch } from "./FormControls";

afterEach(cleanup);

// A switch's track carries exactly one fill. Two utilities for the same
// property on one element resolve by stylesheet order, which drew an "on"
// switch with the off track.
const track = (button: HTMLElement) => button.querySelector<HTMLElement>("[data-switch-track]")!;
const classes = (el: HTMLElement) => el.className.split(/\s+/);

describe("Switch that acts at once", () => {
  it("draws the on track, and only the on track, when on", () => {
    render(<Switch button checked onChange={() => {}} label="Correlation" />);
    const on = track(screen.getByRole("switch", { name: "Correlation" }));
    expect(on.dataset.switchTrack).toBe("on");
    expect(classes(on)).toEqual(expect.arrayContaining(["bg-accent-bright", "ring-accent-bright"]));
    expect(classes(on)).not.toContain("bg-surface-sunken");
    expect(classes(on)).not.toContain("ring-ink-400");
  });

  it("draws the off track, and only the off track, when off", () => {
    render(<Switch button checked={false} onChange={() => {}} label="Correlation" />);
    const off = track(screen.getByRole("switch", { name: "Correlation" }));
    expect(off.dataset.switchTrack).toBe("off");
    expect(classes(off)).toEqual(expect.arrayContaining(["bg-surface-sunken", "ring-ink-400"]));
    expect(classes(off)).not.toContain("bg-accent-bright");
  });
});
