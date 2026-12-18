// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { ScopeBar } from "./AwsPage";

const ACCOUNT = "812345678901";

function renderBar(account = "") {
  render(
    <ScopeBar
      accounts={[{ id: ACCOUNT, name: "vikki-mobile-dev" }, { id: "210987654321", name: "vikki-mobile-prod" }]}
      regions={["ap-southeast-1", "ap-southeast-5", "us-east-1"]}
      account={account}
      region=""
      onAccount={() => {}}
      onRegion={() => {}}
    />,
  );
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
});

afterEach(() => cleanup());

// jsdom has no layout, so these tests check the classes the layout relies on.
describe("ScopeBar, Regions list", () => {
  it("lets the open list grow past the button to show each place in full, inside the screen", () => {
    renderBar();
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = screen.getByRole("listbox", { name: "Regions" });
    const classes = list.className.split(/\s+/);
    expect(classes).toContain("w-max");
    expect(classes).toContain("min-w-full");
    expect(classes.some((c) => c.startsWith("max-w-[min(") && c.includes("calc(100vw-2rem)"))).toBe(true);
    expect(classes).not.toContain("w-full");
    const option = screen.getByRole("option", { name: "us-east-1 N. Virginia" });
    // The option text wraps rather than truncates.
    expect(option.querySelector(".truncate")).toBeNull();
    expect(option.querySelector("[data-option-detail]")?.textContent).toBe("N. Virginia");
  });
});

describe("ScopeBar, Accounts button", () => {
  it("is not held to a fixed width, so it grows with the picked account", () => {
    renderBar(ACCOUNT);
    const button = screen.getByRole("button", { name: `Accounts: vikki-mobile-dev ${ACCOUNT}` });
    const root = button.parentElement as HTMLElement;
    expect(root.className).not.toMatch(/(^|\s)(sm:)?w-\d/);
    expect(root.className).toContain("max-w-full");
  });

  it("shows the whole muted ID once an account is picked; only the name may shorten", () => {
    renderBar(ACCOUNT);
    const button = screen.getByRole("button", { name: `Accounts: vikki-mobile-dev ${ACCOUNT}` });
    const detail = button.querySelector("[data-option-detail]") as HTMLElement;
    expect(detail.textContent).toBe(ACCOUNT);
    expect(detail.className).toContain("shrink-0");
    expect(detail.className).toContain("text-ink-300");
    // The ID is never inside a truncating box; the name is.
    expect(detail.closest(".truncate")).toBeNull();
    const name = button.querySelector("[data-option-label]") as HTMLElement;
    expect(name.textContent).toBe("vikki-mobile-dev");
    expect(name.className).toContain("truncate");
    expect(button.textContent).toBe(`vikki-mobile-dev ${ACCOUNT}`);
    expect(button.textContent).not.toMatch(/[·•∙]| \. /);
  });
});
