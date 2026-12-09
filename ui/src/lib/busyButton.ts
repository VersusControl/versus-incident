import type { MouseEvent } from "react";

/**
 * Props for a button whose own action is still running (a refresh or a
 * retry). The button stays enabled, because a focused button that turns
 * disabled drops keyboard focus to the page. It reports the busy state with
 * aria-disabled instead and ignores presses until the action is done.
 */
export function busyButtonProps(busy: boolean, action: () => void) {
  return {
    "aria-disabled": busy || undefined,
    onClick: (event: MouseEvent<HTMLButtonElement>) => {
      if (busy) {
        event.preventDefault();
        return;
      }
      action();
    },
  };
}
