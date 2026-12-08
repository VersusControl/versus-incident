import { useLayoutEffect, useRef, type FocusEvent } from "react";

type PagerButton = "previous" | "next";

/**
 * Keeps keyboard focus inside a Previous/Next pager. A button that reaches
 * the first or last page turns disabled, and a focused button that turns
 * disabled drops focus to the page; when that happens focus moves to the
 * other button instead. Focus the user moved away on purpose is left alone.
 */
export function usePagerFocus(atFirst: boolean, atLast: boolean) {
  const previous = useRef<HTMLButtonElement>(null);
  const next = useRef<HTMLButtonElement>(null);
  const lastFocused = useRef<PagerButton | null>(null);
  useLayoutEffect(() => {
    const handOff = (from: HTMLButtonElement | null, name: PagerButton, to: HTMLButtonElement | null) => {
      const active = document.activeElement;
      const lost = active === from || (active === document.body || active === null) && lastFocused.current === name;
      if (to && !to.disabled && lost) to.focus();
    };
    if (atLast) handOff(next.current, "next", previous.current);
    if (atFirst) handOff(previous.current, "previous", next.current);
  }, [atFirst, atLast]);
  const track = (name: PagerButton) => ({
    onFocus: () => { lastFocused.current = name; },
    // Only the blur a disabled button causes keeps the claim; leaving by
    // click, Tab or a click on blank space gives focus up for good.
    onBlur: (event: FocusEvent<HTMLButtonElement>) => {
      if (event.relatedTarget || !event.currentTarget.disabled) lastFocused.current = null;
    },
  });
  return { previous, next, track };
}
