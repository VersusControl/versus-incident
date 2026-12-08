// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { busyButtonProps } from "./busyButton";

function Refresh({ busy, action }: { busy: boolean; action: () => void }) {
  return <button type="button" {...busyButtonProps(busy, action)}>Refresh</button>;
}

describe("busyButtonProps", () => {
  afterEach(cleanup);

  it("runs the action when idle and marks nothing busy", () => {
    const action = vi.fn();
    render(<Refresh busy={false} action={action} />);
    const button = screen.getByRole("button", { name: "Refresh" });
    expect(button.hasAttribute("aria-disabled")).toBe(false);
    fireEvent.click(button);
    expect(action).toHaveBeenCalledOnce();
  });

  it("keeps a busy button enabled and focused, and ignores presses", () => {
    const action = vi.fn();
    const { rerender } = render(<Refresh busy={false} action={action} />);
    const button = screen.getByRole("button", { name: "Refresh" });
    button.focus();
    rerender(<Refresh busy action={action} />);
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    expect(document.activeElement).toBe(button);
    fireEvent.click(button);
    fireEvent.keyDown(button, { key: "Enter" });
    expect(action).not.toHaveBeenCalled();
  });
});
