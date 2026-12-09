// @vitest-environment jsdom
import { useState } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HASH_MARK_MS, HASH_TARGET_ATTR, useScrollToHash } from "./useScrollToHash";

/** A page whose target row appears only after its data "loads" (the button). */
function Page({ ready = true }: { ready?: boolean }) {
  useScrollToHash(ready);
  const [loaded, setLoaded] = useState(false);
  return (
    <div>
      <button type="button" onClick={() => setLoaded(true)}>
        load
      </button>
      {loaded && <p id="calls-per-day">Calls a day</p>}
    </div>
  );
}

function at(url: string, ready = true) {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <Page ready={ready} />
    </MemoryRouter>,
  );
}

let scrolled: Array<{ el: Element; options: ScrollIntoViewOptions | boolean | undefined }>;
let reduced: boolean;

beforeEach(() => {
  scrolled = [];
  reduced = false;
  Element.prototype.scrollIntoView = function (this: Element, options?: ScrollIntoViewOptions | boolean) {
    scrolled.push({ el: this, options });
  };
  window.matchMedia = ((query: string) => ({
    matches: query.includes("prefers-reduced-motion") && reduced,
    media: query,
    onchange: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    dispatchEvent: () => false,
  })) as typeof window.matchMedia;
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("scroll to the URL's hash", () => {
  it("waits for a row drawn after the data loads, then centres and marks it", async () => {
    at("/aws/settings#calls-per-day");
    expect(scrolled).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    const row = await screen.findByText("Calls a day");
    await vi.waitFor(() => expect(scrolled).toHaveLength(1));
    expect(scrolled[0].el).toBe(row);
    expect(scrolled[0].options).toEqual({ behavior: "smooth", block: "center" });
    expect(row.hasAttribute(HASH_TARGET_ATTR)).toBe(true);
  });

  it("jumps without animation when the user asks for reduced motion", () => {
    reduced = true;
    at("/aws/settings#calls-per-day");
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    return vi.waitFor(() => expect(scrolled[0]?.options).toEqual({ behavior: "auto", block: "center" }));
  });

  it("clears the mark after a moment", async () => {
    vi.useFakeTimers();
    at("/aws/settings#calls-per-day");
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    const row = screen.getByText("Calls a day");
    // The observer reports the new row as a microtask, which fake timers leave alone.
    await act(async () => {
      await Promise.resolve();
    });
    expect(row.hasAttribute(HASH_TARGET_ATTR)).toBe(true);
    act(() => {
      vi.advanceTimersByTime(HASH_MARK_MS - 1);
    });
    expect(row.hasAttribute(HASH_TARGET_ATTR)).toBe(true);
    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(row.hasAttribute(HASH_TARGET_ATTR)).toBe(false);
  });

  it("does nothing until the page says it is ready, or without a hash", async () => {
    at("/aws/settings#calls-per-day", false);
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    await screen.findByText("Calls a day");
    await act(async () => {
      await Promise.resolve();
    });
    expect(scrolled).toHaveLength(0);
    cleanup();
    at("/aws/settings");
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    await screen.findByText("Calls a day");
    await act(async () => {
      await Promise.resolve();
    });
    expect(scrolled).toHaveLength(0);
    // A third page that does scroll proves the observer would have fired by now.
    cleanup();
    at("/aws/settings#calls-per-day");
    fireEvent.click(screen.getByRole("button", { name: "load" }));
    await vi.waitFor(() => expect(scrolled).toHaveLength(1));
  });
});
