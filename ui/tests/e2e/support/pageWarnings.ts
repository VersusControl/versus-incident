import type { Locator, Page } from "@playwright/test";

// The page's warnings live behind one amber icon beside the title in the top
// bar. These open it the way a reader does, so a spec reads each warning's
// data hooks inside the panel.

/** The warnings icon in the top bar; it is absent when the page has no warning. */
export function pageWarningsButton(page: Page): Locator {
  return page.locator("button[data-page-warnings]");
}

/** The open warnings panel. */
export function pageWarningsPanel(page: Page): Locator {
  return page.locator("[data-page-warnings-panel]");
}

/**
 * Hovers the warnings icon and returns the open panel, or null when the page
 * has no warning.
 */
export async function openPageWarnings(page: Page): Promise<Locator | null> {
  const button = pageWarningsButton(page);
  if ((await button.count()) === 0) return null;
  if ((await button.getAttribute("aria-expanded")) !== "true") await button.hover();
  const panel = pageWarningsPanel(page);
  await panel.waitFor({ state: "visible", timeout: 5_000 });
  return panel;
}

/**
 * Opens the panel without moving the mouse or scrolling the page, so a spec
 * can read the warnings mid-flow and put the page back as it was with
 * closePageWarnings. Returns whether the page has warnings.
 */
export async function peekPageWarnings(page: Page): Promise<boolean> {
  const button = pageWarningsButton(page);
  if ((await button.count()) === 0) return false;
  await button.dispatchEvent("mouseover");
  await pageWarningsPanel(page).waitFor({ state: "visible", timeout: 5_000 });
  return true;
}

/** Closes a panel peekPageWarnings opened: the pointer leaves the icon. */
export async function closePageWarnings(page: Page): Promise<void> {
  const button = pageWarningsButton(page);
  if ((await button.count()) > 0) await button.dispatchEvent("mouseout");
  await pageWarningsPanel(page).waitFor({ state: "detached", timeout: 5_000 });
}
