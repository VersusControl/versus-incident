import { fireEvent } from "@testing-library/react";

/** The page's warnings icon in the top bar, or null when the page has no warning. */
export function pageWarningsButton(): HTMLElement | null {
  return document.querySelector<HTMLElement>("button[data-page-warnings]");
}

/** Opens the warnings panel from the top-bar icon and returns it, or null when the page has no warning. */
export function openPageWarnings(): HTMLElement | null {
  const button = pageWarningsButton();
  if (!button) return null;
  if (button.getAttribute("aria-expanded") !== "true") fireEvent.click(button);
  return document.querySelector<HTMLElement>("[data-page-warnings-panel]");
}
