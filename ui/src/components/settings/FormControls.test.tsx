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

describe("Disabled switch", () => {
  const parts = (input: HTMLElement) =>
    [...input.parentElement!.querySelectorAll<HTMLElement>("span[aria-hidden]")] as [HTMLElement, HTMLElement];

  // A locked switch that is on must not read as one the user can change.
  it("dims a disabled checkbox switch's track and thumb and shows the not-allowed cursor", () => {
    render(<Switch checked disabled onChange={() => {}} label="Logs learning" />);
    const input = screen.getByRole("switch", { name: "Logs learning" });
    const [trackEl, thumb] = parts(input);
    expect(classes(trackEl)).toContain("peer-disabled:opacity-50");
    expect(classes(thumb)).toContain("peer-disabled:opacity-70");
    expect(classes(input)).toContain("disabled:cursor-not-allowed");
    expect(classes(input.parentElement!)).toContain("has-[:disabled]:cursor-not-allowed");
  });

  // On keeps the accent fill and off keeps the grey fill when disabled, so the
  // two differ by colour and not only by where the thumb sits.
  it.each([true, false])("keeps a disabled checkbox switch's own fill when checked is %s", (checked) => {
    render(<Switch checked={checked} disabled onChange={() => {}} label="Logs learning" />);
    const input = screen.getByRole<HTMLInputElement>("switch", { name: "Logs learning" });
    expect(input.checked).toBe(checked);
    const [trackEl] = parts(input);
    expect(classes(trackEl)).toEqual(
      expect.arrayContaining(["bg-surface-sunken", "ring-ink-400", "peer-checked:bg-accent-bright", "peer-checked:ring-accent-bright"]),
    );
    // No utility repaints the fill or the ring of a disabled switch.
    expect(classes(trackEl).filter((c) => c.startsWith("peer-disabled:"))).toEqual(["peer-disabled:opacity-50"]);
  });

  it("draws a disabled button switch that is on with the dimmed accent track", () => {
    render(<Switch button checked disabled onChange={() => {}} label="Correlation" />);
    const button = screen.getByRole("switch", { name: "Correlation" });
    const on = track(button);
    expect(classes(on)).toEqual(expect.arrayContaining(["bg-accent-bright", "ring-accent-bright", "opacity-50"]));
    expect(classes(on)).not.toContain("bg-surface-sunken");
    expect(classes(button.querySelector<HTMLElement>("span[aria-hidden]:not([data-switch-track])")!)).toContain("opacity-70");
    expect(classes(button)).toContain("disabled:cursor-not-allowed");
  });

  it("draws a disabled button switch that is off with the dimmed grey track", () => {
    render(<Switch button checked={false} disabled onChange={() => {}} label="Correlation" />);
    const off = track(screen.getByRole("switch", { name: "Correlation" }));
    expect(classes(off)).toEqual(expect.arrayContaining(["bg-surface-sunken", "ring-ink-400", "opacity-50"]));
    expect(classes(off)).not.toContain("bg-accent-bright");
  });

  it("does not dim a switch that is enabled", () => {
    render(<Switch button checked onChange={() => {}} label="Correlation" />);
    const button = screen.getByRole("switch", { name: "Correlation" });
    expect(button.querySelectorAll(".opacity-50, .opacity-70")).toHaveLength(0);
  });
});
